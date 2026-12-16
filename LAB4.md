# Lab 4: Runtime. abox + AX + Agent Substrate, отложенные задачи always-on агента

Курс Fwdays «Always-on Agents», лекция 4 (7.12): Agent Substrate, agentgateway, kagent, AX.
Окружение: Ubuntu, 8 CPU / 31 GB, **rootless Docker**, kind-кластер `abox` (3 ноды, k8s 1.37), ветка abox `feat/ax-studio`, AX / AX Studio v0.4.0-rc.2, Substrate 1.0.1.

| Пункт задания | Результат |
|---|---|
| 1. Развернуть abox и починить доступ always-on агента к x-ray и k8s/gh MCP | ✅ Pod и AX Task: `xray`, `k8s`, `gh` → `mcp server connected` |
| 2. AX и AX Studio | ✅ Studio, `ax get/describe`, Gateway с egress-правилами |
| 3. Sample sandbox и контроллеры AX | ✅ своя песочница, suspend/resume, checkpoint/restore, что именно сохраняется |
| MAX: свои акторы и планирование («cluster report in 5 min») | ✅ `schedule_task` → task-актор → асинхронный ответ в чате; бронь переживает перезапуск агента |

---

## 1. abox и доступ агента к x-ray / k8s / gh

```bash
cd ~/lab/abox && git checkout feat/ax-studio
source ~/.gemini-key; source ~/.github-mcp-token; export GITHUB_PERSONAL_ACCESS_TOKEN=$MCP_GITHUB_TOKEN
make run            # tofu → kind + Flux Operator → releases (Substrate, AX, x-ray, agentgateway, kagent, alwayson)
make alwayson-xray  # тенанты alwayson / alwayson-ate в x-ray, ключи в Secret'ы, rollout restart Pod'а
```

alwayson в abox работает в двух режимах:

- **Pod** (`alwayson/alwayson`): x-ray по `http://xray.xray.svc/mcp/t/alwayson`, ключи из Secret'ов через `envFrom`.
- **AX Task** (актор Substrate в gVisor-песочнице): ключей внутри нет, в env стоит `replaced-by-egress`. Заголовки `Authorization` и `x-goog-api-key` подставляет egress-gateway из `ate-secret://…/ax-system/<secret>`.

### Проблема 1: актор не стартует, `runsc create: exit status 128`

Job `alwayson-task` бесконечно ретраил `ax resume task`. В логах воркера `ax-pool` была причина:

```
FATAL ERROR: creating container: cannot set up cgroup for root:
configuring cgroup: mandatory cgroup controller "cpuset" is missing
```

gVisor создаёт cgroup для каждого актора и требует контроллер `cpuset`. Обычные поды без него работают, есть только предупреждение `FailedNodeAllocatableEnforcement`. Прошли цепочку cgroup ноды `abox-worker` до корня:

| уровень | получил (`controllers`) | отдал детям (`subtree_control`) |
|---|---|---|
| `/` | `cpuset cpu io memory …` | `cpuset cpu io memory pids` |
| `/user.slice` | `cpuset cpu io memory pids` | **`cpu memory pids`** ← теряется здесь |
| `…/user@1000.service/…/docker-<id>.scope` (нода kind) | `cpu memory pids` | `cpu memory pids` |

Путь `/user.slice/user-1000.slice/user@1000.service/…` показал, что Docker здесь **rootless**. systemd по умолчанию делегирует пользовательскому менеджеру только `cpu memory pids`. В Codespaces у автора курса Docker rootful, поэтому там этой проблемы нет.

**Фикс** (`lab4/delegate.conf`). Сделали без перезагрузки:

```bash
sudo mkdir -p /etc/systemd/system/user@.service.d
printf '[Service]\nDelegate=cpu cpuset io memory pids\n' | sudo tee /etc/systemd/system/user@.service.d/delegate.conf
sudo systemctl daemon-reload            # user@1000.service сразу получил cpuset/io
systemctl --user daemon-reexec          # пользовательский systemd перечитал маску (сессия не рвётся)
systemctl --user restart docker         # rootless dockerd
docker run --rm alpine cat /sys/fs/cgroup/cgroup.controllers   # cpuset cpu io memory pids
make down && make run                   # новые ноды kind получают cpuset
```

После этого в логе воркеров появилось `cgroup delegation ready controllers=[cpuset cpu io memory pids]`, а затем `Actor started`.

### Проблема 2: у актора `x-ray: Unauthorized`

```
"server":"xray","message":"mcp server connect failed","error":"calling \"initialize\": … Unauthorized"   17:59:05Z
```

`seed.sh` кладёт в `ax-system/alwayson-ate-xray` плейсхолдер. Актор стартовал в 17:59:05, а настоящий ключ `make alwayson-xray` записал позже. alwayson подключается к MCP только при старте, а `make alwayson-xray` перезапускает **только Pod**, но не Task.

**Фикс:** принудительный upgrade HelmRelease. Он заново запускает post-upgrade хук (`ax delete` → `apply` → `resume`):

```bash
TS=$(date +%s); kubectl -n alwayson annotate helmrelease alwayson --overwrite \
  reconcile.fluxcd.io/requestedAt=$TS reconcile.fluxcd.io/forceAt=$TS
```

Появился новый актор `e15b12c1…`, и у него `gh`, `k8s` и `xray` в состоянии `mcp server connected` (`lab4/task-mcp.log`). В Pod-режиме все три подключены (`lab4/pod-mcp.log`).

---

## 2. AX и AX Studio

- **Studio** (`http://127.0.0.1:8080`, `make studio`): Task `alwayson` в состоянии Running, 1 песочница, `500m CPU · 768Mi`, кнопки Suspend/Delete.
- **CLI**: `ax get tasks|gateways|workspaces|models`, `describe task|gateway`, `suspend/resume`, `ssh`.
- **Gateway `alwayson`** — это сетевой периметр актора (`lab4/gateway-describe.txt`). Всё, что не в списке, закрыто:

  | egress | зачем | секрет подставляет gateway |
  |---|---|---|
  | `tlsPassthrough: kubernetes.default.svc` | k8s MCP (свой SA-токен, TLS насквозь) | — |
  | `https: agentgateway-external…` | x-ray | `alwayson-ate-xray` → `Authorization` |
  | `https: generativelanguage.googleapis.com` | Gemini | `alwayson-gemini` → `x-goog-api-key` |
  | `https: api.github.com, raw.githubusercontent.com` | GitHub MCP | `alwayson-github` → `Authorization` |

- `ax ssh alwayson` → `task does not expose guest services; set spec.debug: true`. В боевую задачу shell'ом не зайти, пока она явно не помечена как debug.

---

## 3. Sample sandbox и контроллеры AX

Своя песочница `lab4-sandbox` (`lab4/sandbox-task.yaml`): alpine, счётчик раз в 5 с, `debug: true`, без Gateway (наружу ходить нельзя).

- `image: alpine:3.20` → `must be pinned by digest (changing the image invalidates snapshots)`. Снимок привязан к конкретной ФС образа, поэтому нужен `image@sha256:…`.
- Внутри: `Linux actor 4.19.0-gvisor`, `dmesg`: «Starting gVisor… Synthesizing system calls…». Это ядро-песочница, а не ядро хоста.

**suspend → resume.** На уровне Substrate это настоящий checkpoint/restore (`lab4/sandbox-checkpoint-restore.log`, логи `atelet`):

```
/atelet.Atelet/Run         18:13:44  err:null
/atelet.Atelet/Checkpoint  18:14:05  err:null   worker_checkpoint ≈ 0.033 s
/atelet.Atelet/Restore     18:15:11  err:null   total ≈ 0.057 s
ate.snapshot.fidelity=rootfs  ate.snapshot.kind=local  ate.sandbox.class=gvisor
```

Что именно сохраняется (`lab4/sandbox-persistence.txt`):

| путь | тип | после suspend/resume |
|---|---|---|
| `/tmp/mark` | tmpfs | ❌ пропал |
| `/root/mark` | overlay (rootfs) | ✅ сохранился |
| `/workspace/mark` | tmpfs, durable dir Substrate | ✅ сохранился |
| процессы, счётчик, `uptime` | память | ❌ `ax-runner` заново запускает `commands` |

Первая гипотеза («замораживается память процесса») **не подтвердилась**. В этой конфигурации снимок делается с `fidelity=rootfs`: агента можно усыпить за ~35 мс и разбудить за ~57 мс, файлы и `/workspace` остаются, но процесс стартует заново. Отсюда требование к always-on агенту: **всё состояние, которое должно пережить сон, хранить вне процесса** (x-ray, `/workspace`). На этом построен MAX.

---

## 4. MAX: отложенные задачи и task-акторы

Требование из лекции: агент **бронирует** отложенную задачу («cluster report in 5 min»), **порождает task-актора**, а ответ приходит **асинхронно через основного агента**.

### Как устроено

```
чат: «Пришли отчёт по кластеру через 5 минут»
  └─ модель → schedule_task(task, in_minutes)       ← сразу отвечает: «sch-xxxx, в 20:40»
       └─ бронь → x-ray (type=scheduled, memory_key=schedule:<id>, status=pending)
планировщик (тик 1 с) → срок наступил
  └─ task-актор: отдельный chat.Engine, свои лимиты и таймаут,
     только read-only инструменты, БЕЗ schedule_task (нет рекурсивных броней)
       └─ результат → x-ray (status=done) + /api/scheduled
UI (опрос 10 с) → «⏰ Scheduled task sch-xxxx: …» в чате + в history основного агента
list_scheduled → основной агент отвечает на «где мой отчёт?»
при старте агента → брони поднимаются из x-ray, прерванные (running) перезапускаются
```

### Код (ветка `chat-max-turns`)

| файл | что |
|---|---|
| `internal/schedule/schedule.go` | планировщик: `Schedule`, `List`, `Start` (restore из x-ray + тик), запуск акторов, сохранение статусов |
| `internal/chat/chat.go` | инструменты `schedule_task(task, in_minutes 1–1440)` и `list_scheduled(status?)` |
| `cmd/alwayson/main.go` | `newScheduler`: task-актор = `chat.Engine` без планировщика + промпт задачи («Never change the cluster») |
| `internal/ui/ui.go`, `static/{api,chat}.js` | `GET /api/scheduled`; чат показывает готовые результаты как сообщение агента |
| `internal/config/config.go` | `--scheduler` (on), `--scheduler-max-pending` (10) |
| `docs/chat-system-prompt.md` | правило: «позже / через N минут» → `schedule_task`, не делать сразу |
| тесты | `internal/schedule/schedule_test.go` (срок, ошибка актора, лимиты, **restore из памяти**), `internal/chat/schedule_test.go`, `internal/ui/scheduled_test.go` |

Попутно поправлен тест lab 2 `TestToolBudget`: после исчерпания бюджета декларации остаются, а модели ставится `NoToolCalls`.

```bash
go test ./internal/schedule/ ./internal/chat/ ./internal/ui/ ./internal/config/   # ok ×4
```

### Запуск против abox

```bash
kubectl -n xray port-forward svc/xray 8085:80 &
export MCP_XRAY_TOKEN=$(kubectl -n alwayson get secret alwayson-xray -o jsonpath='{.data.MCP_XRAY_TOKEN}' | base64 -d)
./bin/alwayson --context kind-abox --workspace=abox --gemini --chat-model=gemini-3.5-flash-lite \
  --chat-max-turns=12 --reflection=false --mcp-listen :8091 \
  --mcp-server=xray=http://127.0.0.1:8085/mcp/t/alwayson --xray-memory-map=mem.alwayson \
  --chat-prompt-seed=docs/chat-system-prompt.md --daily-cost-limit 1 --log-level info > lab4/scheduler-run.log 2>&1 &
```

`--xray-memory-map=mem.alwayson` обязателен: в режиме тенантов память лежит в `mem.<tenant>`, иначе брони не сохранятся.

### Демо 1: бронь → актор → асинхронный ответ

| время | событие |
|---|---|
| 20:34:06 | чат: «Пришли отчёт по кластеру через 1 минуту» → `task booked job=sch-da68d6c1 due_at=20:35:05`, агент сразу ответил id и временем |
| 20:35:06 | `task actor started late=877ms` |
| 20:35:33 | `task actor finished status=done latency_ms=27609 result_chars=1041` |
| 20:35:4x | в чате сам появился «⏰ Scheduled task `sch-da68d6c1`» с отчётом |

Актор сам нашёл реальные проблемы кластера: HelmRelease `ego` (`ChartPullError ego:0.8.3 not found`) валит health check Kustomization `releases`, `FailedMount` томов `servicedns`/`podidentity` в `ate-system` на старте, `NodeNotReady` у `abox-control-plane`. 0 открытых issues, 45 Warning-событий за час.

### Демо 2: бронь переживает перезапуск агента

| время | событие | процесс |
|---|---|---|
| 20:38:29 | перезапуск: `bookings loaded from x-ray loaded=1` | №2 |
| ~20:39 | бронь `sch-64bfe23b`, срок 20:42:20 | №2 |
| 20:39:42 | перезапуск: `bookings loaded loaded=2` | №3 |
| 20:42:20 | `task actor started job=sch-64bfe23b late=975ms` | №3 |
| 20:42:48 | `task actor finished status=done result_chars=945` | №3 |

Бронь принял один процесс, а выполнил другой, поднявший её из x-ray. Это ровно то, что нужно после AX suspend/resume с `fidelity=rootfs` (раздел 3).

### Что дальше (вариант B)

Сейчас task-актор логический (горутина и отдельный `chat.Engine`). Следующий шаг: на каждую бронь создавать **отдельный AX Task** `report-<id>` (тот же образ alwayson в one-shot режиме, свой Gateway только с k8s и x-ray), результат забирать из x-ray. Для этого актору нужен доступ к ax-server: egress-правило, credential и RBAC.

---

## 5. Найденные проблемы abox (кандидаты в issues)

1. **Rootless Docker**: gVisor-акторам нужен `cpuset`; без `Delegate=cpu cpuset io memory pids` для `user@.service` любой AX Task падает с `runsc create: exit status 128`. Стоит проверять это в `setup.sh`.
2. **`make alwayson-xray`** обновляет ключ, но перезапускает только Pod. AX Task остаётся с плейсхолдером (`Unauthorized`) до принудительного upgrade.
3. В чарте нет `--xray-memory-map=mem.<tenant>` (`no maps registered` для `session`) и не загружен каталог `trial-triage-services` в тенант.
4. HelmRelease `ego`: `oci://ghcr.io/triageagent-dev/charts/ego:0.8.3 not found`. Из-за него `releases` Kustomization не становится Ready.

## 6. Безопасность

- Ключи (Gemini, GitHub PAT read-only, x-ray admin и тенантов) лежат только в файлах `chmod 600` вне репозитория и в Secret'ах. На экран выводились только длина и префикс.
- Файлы в `lab4/` проверены на `xat_|github_pat_|AQ\.`: совпадений нет.
- MCP-серверы read-only, task-актору запрещено менять кластер, AX-актор ходит наружу только через Gateway.

## Файлы

`lab4/`: `delegate.conf`, `errors-before-fix.log`, `pod-mcp.log`, `task-mcp.log`, `task-describe.txt`, `gateway-describe.txt`, `sandbox-task.yaml`, `sandbox-checkpoint-restore.log`, `sandbox-persistence.txt`, `scheduler.log`, скриншоты `studio-home.png`, `scheduler-booked.png`, `scheduler-report.png`.
