# Lab 5: Temporal. Durable workflows для always-on агента

Курс Fwdays «Always-on Agents», лекция 5 (9.12): workflows вместо цепочек job'ов, Temporal как «пульт», лидер и споты, Matrix-комнаты, application controller.
Окружение: Ubuntu, rootless Docker, kind-кластер `abox`, ветка abox **`feat/temporal-demo`**. Версии: alwayson chart/image **0.14.5**, Temporal Web UI 2.56.4, Go SDK 1.52.0, ego 0.10.3. Модели: лидер, споты и чат работают на **Gemini** (`gemini-3.5-flash-lite` для durable, `gemini-3-flash-preview` для чата), а не на Claude, как задумано в chart (см. раздел 4).

| Пункт задания | Результат |
|---|---|
| 1. Воспроизвести демо | ✅ `make demo` → RCAWorkflow + SpotWorkflow нашли `nginx:no-such-tag`, отчёт в Matrix; `make demo-fix` → Application `Ready=True`, issue закрылся сам |
| MAX: Temporal workflow / «status in 5 minutes» | ✅ из чата `start_rca(watch)` → `WatchWorkflow` на durable timer 5m: 3 проверки (15:24, 15:30, 15:35), статус на момент проверки, итог сверен с кластером, workflow COMPLETED |
| 3. Выбрать workflows под свои задачи | ✅ раздел 3: AWS Security Audit agent, какие паттерны Temporal подходят и почему |

---

## 1. Демо из лекции

### Запуск

```bash
cd ~/lab/abox && git checkout feat/temporal-demo
source ~/.gemini-key; source ~/.github-mcp-token
make run          # tofu → kind + Flux → releases: temporal, matrix, application, ego, alwayson 0.14.5
make ui           # port-forward: 8090 alwayson, 8008 Cinny, 6167 matrix, 8233 Temporal, 8001 ego
make demo         # Deployment demo-web с образом nginx:no-such-tag + Application demo-web
```

После старта лидер (`alwayson` Pod) поднимает Temporal-воркер на очереди `alwayson-leader` и три вечных workflow: `alwayson-rsi-loop` (RSIWorkflow), `alwayson-reflection-loop` и `alwayson-reasoning-loop` (LoopWorkflow). Лупы ждут на таймере и запускают проход (ReflectionWorkflow / ReasoningWorkflow) только когда что-то поменялось. Поэтому в Temporal видно одну job на каждую реальную работу, а не на каждый пустой тик.

### RCA: лидер и спот

```bash
curl -s -X POST localhost:8090/api/durable/rca -H 'Content-Type: application/json' \
  -d '{"Subject":"demo-web cannot start: ImagePullBackOff","Namespace":"default"}'
# {"hypothesis":"demo-web is failing to start with ImagePullBackOff ... invalid image name or registry authentication issue.","id":"rca-req-3361b22589a0d229"}
```

![temporal workflows](lab5/03-temporal-workflows-demo.png)
![rca api](lab5/04-rca-api-hypothesis.png)

| Workflow | Тип | Очередь | Итог |
|---|---|---|---|
| `rca-req-3361b22589a0d229` | RCAWorkflow (лидер) | `alwayson-leader` | COMPLETED, 41 s, 135 событий |
| `ao-rca-89924f23a4-1` | SpotWorkflow (child) | `ao-rca-89924f23a4` | COMPLETED, 35.8 s, 224 события |

Шаги спота: `model call 1` (гипотеза «invalid image or registry auth») → `tool pods_list_in_namespace` → `model call 3` → `tool pods_get` → `model call 4` («non-existent image tag `nginx:no-such-tag`») → ответ:

> The demo-web pod is failing with ImagePullBackOff because its container image is configured with a non-existent tag (`nginx:no-such-tag`). Update the deployment's container image reference to a valid tag.

Гипотеза уточнилась фактами из инструментов. Это grounding из лекции: модель сначала предполагает, потом проверяет.

**Что видно на таймлайнах:**

![rca timeline](lab5/05-rca-workflow-timeline.png)
![spot timeline](lab5/06-spot-workflow-timeline.png)

- **Child workflow.** Спот — отдельный workflow в своей очереди. Лидер держит у себя только оркестрацию, а сам спот живёт в AX Task (gVisor-актор), который после работы уходит в `Suspended`.
- **Heartbeat/progress.** Спот шлёт лидеру сигналы `progress`. У лидера на каждый такой сигнал заводится таймер `NN (3m)`: если спот 3 минуты молчит, лидер считает его зависшим.
- **Каждый вызов модели или инструмента — отдельная activity** (`googleadk.ListMcpTools`, `SpotRoomNews`, `SpotRoomSay`…). Поэтому durable: после падения workflow продолжается с последней завершённой activity и не повторяет сделанное.
- **Финал у лидера:** `Answer → OpenRoom → Post → Remember → Remove`. Лидер отвечает, открывает комнату задачи в Matrix, публикует итог, записывает его в x-ray память и убирает спота.
- Результат самого SpotWorkflow — `{"Text":"","Resolved":false}`. Ответ ушёл родителю сигналом, а не return value.

### Matrix

Лидер приглашает оператора в 4 комнаты: Reasoning spot, Reflection spot, Investigation spot, alwayson team (тот же чат, что в веб-UI). В Cinny приглашения лежат под фильтром **Public**, не Primary.

![matrix invites](lab5/07-matrix-invites.png)

### Починка и автозакрытие issue

```bash
make demo-fix     # kubectl -n default set image deployment/demo-web nginx=nginx:1.27
```

```
Ready=True all components ready
demo-web-6bb474db4d-9wsq8   1/1   Running
{"component":"applications","application":"default/demo-web","ready":"True","reason":"ComponentsReady","was":"False","closed":["iss-3"]}
```

![demo fix](lab5/08-demo-fix-issue-autoclosed.png)

Issue `iss-3` закрыл **application controller** без участия человека: Application `demo-web` перешёл из `False` в `True`, и лидер закрыл связанные issues.

---

## 2. MAX: «status in 5 minutes» на Temporal

### Писать код не пришлось: в 0.14.5 это уже есть

В лабе 4 я сделал планировщик сам (`schedule_task`, бронь в x-ray, task-актор). Его минус в том, что брони не видно в Temporal. В ветке `feat/temporal-demo` лидер даёт чату инструменты (`internal/durable/tools.go`):

| Инструмент | Что делает |
|---|---|
| `start_rca {subject, namespace, object, watch}` | RCA спотом; при `watch:true` после отчёта запускается child `WatchWorkflow` |
| `get_investigation {id}` | состояние RCA/watch (query `status`) |
| `control_watch {id, stop, every_minutes}` | сигнал watch: остановить или поменять интервал |
| `run_reasoning` | внеочередной проход reasoning |

`WatchWorkflow` (`internal/durable/workflows.go`) устроен так:

```go
// WatchWorkflow is the long-running task: wait on a durable timer (which a
// signal can change or end), wake the spot, check, suspend it again,
// until the problem is gone or the time is up.
sel.AddReceive(control, ...)                          // signal: stop / every
sel.AddReceive(messages, ...)                         // сообщение в комнате → проверить сейчас
sel.AddFuture(workflow.NewTimer(tctx, wait), ...)     // durable timer, по умолчанию 5m (watchEvery), срок 30m (watchFor)
...
if v.Resolved { ExecuteActivity(leaderActs.Check, ns, object) }  // слову спота не верим, сверяем с кластером
```

Это ровно тест из лекции: у модели есть инструмент планирования, бронь видна в Temporal, через 5 минут приходит статус на тот момент, ответ идёт через лидера.

### Прогон

```bash
make demo   # снова nginx:no-such-tag
```

Получился rolling update: новый под `…-6768749f44-zjvp9` в `ImagePullBackOff`, а старый `…-9wsq8` (`nginx:1.27`) продолжает работать. Сервис жив, но выкатка застряла. `judge()` в `internal/durable/health.go` проверяет не только `readyReplicas`, но и `updatedReplicas` (`1 of 1 ready, 0 up to date` → unhealthy), поэтому watch не объявит «resolved» раньше времени.

Запрос в чат alwayson (8090):

```
demo-web in namespace default (Deployment/demo-web) is failing again. Start an RCA with watch enabled and give me the status every 5 minutes until it is fixed.
```

![chat](lab5/09-chat-start-rca-watch.png)

Модель вызвала `start_rca`. Workflow id детерминированный, `rca-auto-<ns>-<kind>-<name>` = `rca-auto-default-deployment-demo-web`, так что повторный запрос по тому же объекту не создаст дубль. В Input watch стоит `"Subject":"demo-web in namespace default is failing again"`, то есть формулировка из моего сообщения: workflow запустил именно чат.

**Проверено по Temporal, а не по словам модели:**

![watch running](lab5/10-temporal-watch-running.png)
![watch timer + signal](lab5/11-watch-timer-signal.png)

- `Timer 5 (5m)` — бронь «проверь через 5 минут».
- Через ~10 s пришёл **сигнал `watch`** (модель дополнительно вызвала `control_watch every_minutes=5`). `waitForCheck` отменил старый таймер и завёл новый `Timer 11 (5m)`. Это **signal + durable timer**: таймер хранится в Temporal, а не в памяти пода, поэтому переживает рестарт лидера, и его можно перенастроить сигналом.

![watch progress/suspend](lab5/12-watch-progress-suspend-timer.png)

На каждой проверке: `TimerFired` → лидер **будит** спот (`ao-watch-172907ecd3-N`) → пары `progress` + `NNN (3m)` (heartbeat) → `Answer` → **`Suspend`** (спот спит до следующей брони) → новый `Timer (5m)`.

### Статус каждые 5 минут

| Проверка | Спот | Статус |
|---|---|---|
| 15:23:56 → 15:24:30 | `ao-watch-172907ecd3-1` | «The demo-web deployment is still failing with ImagePullBackOff … nginx:no-such-tag» |
| 15:29:31 → 15:30:01 | `ao-watch-172907ecd3-2` | «The demo-web pod is still failing with ImagePullBackOff …» (началась примерно одновременно с `demo-fix`) |
| 15:35:06 → 15:35:31 | `ao-watch-172907ecd3-3` | «The demo-web pod in namespace default is now Running and healthy.» |

![query status](lab5/13-watch-query-status.png)
![matrix checks](lab5/14-matrix-watch-checks.png)

Query `status` берёт значения из состояния workflow (`State: "waiting (spot suspended)"`, `Agent`, `Checks[]`), а не из того, что модель написала в чате. Промежуточные статусы watch публикует в **комнату задачи** (Matrix → Investigation spot), а в командный чат идёт только итог RCA.

Кластер на момент третьей проверки:

```
Ready=True all components ready
1/1 ready, 1 up to date
demo-web-6bb474db4d-9wsq8   1/1   Running   0   18m
```

![cluster healthy](lab5/15-cluster-healthy.png)

Под тот же (`…-9wsq8`, 18m): `set image nginx:1.27` вернул Deployment к шаблону старого ReplicaSet, поэтому Kubernetes просто удалил сломанный под. По сути это rollback без нового пода.

Итог: `watch-rca-auto-default-deployment-demo-web` и `rca-auto-default-deployment-demo-web` → **COMPLETED** в 15:35:32.

![all completed](lab5/16-temporal-all-completed.png)

### Чем это лучше моего планировщика из лабы 4

| | Лаба 4 (`schedule_task`) | Лаба 5 (`WatchWorkflow`) |
|---|---|---|
| Где живёт бронь | x-ray запись + горутина в поде, восстановление при старте | durable timer в Temporal |
| Видимость | `/api/scheduled`, UI | Temporal UI: таймеры, сигналы, query `status`, история |
| Управление | только отмена | сигнал: интервал / stop / «проверь сейчас» сообщением в комнате |
| Повтор | разовый | цикл до `resolved` или `watchFor` |
| Проверка результата | слово модели | спот + `leaderActs.Check` по статусу объекта в кластере |
| Ресурсы между проверками | — | спот `Suspend` (gVisor checkpoint), `Pending Activities 0` |

---

## 3. Какие workflows подходят под мои задачи

Моя задача — **AWS Security Audit agent** (репо `PLeS207/aws-security`): сначала разовый аудит-отчёт по аккаунту клиента, потом мониторинг 24/7. Вот как ложатся паттерны из лекции:

| Задача | Паттерн Temporal | Почему |
|---|---|---|
| Разовый аудит аккаунта | **fan-out** child workflows: по регионам и сервисам (IAM, S3, EC2/SG, RDS, CloudTrail, KMS…), потом **fan-in** в отчёт | десятки регионов и сервисов параллельно; сбой одного региона перезапускается отдельно, остальная работа не теряется |
| Сбор данных через AWS API | activities с **retry policy** и **heartbeat** | throttling AWS API, длинные пагинации (`ListObjects`, CloudTrail lookup); heartbeat с курсором продолжает с места обрыва |
| Long-running проверки (Access Analyzer, Config, Security Hub, Inspector) | **polling** с durable timer | сканеры отвечают асинхронно, ждём таймером, а не держим воркер |
| Мониторинг 24/7 | **Temporal Schedule** + LoopWorkflow «смотри, что поменялось» (как reflection-loop) | job только когда есть дельта; **continue-as-new**, чтобы история не росла |
| Ремедиация (закрыть публичный S3, SG 0.0.0.0/0) | **human-in-the-loop**: workflow ждёт сигнал `approve` от оператора в Matrix или Slack с таймаутом | в аккаунте клиента агент сам ничего не меняет, политика в коде, не в промпте |
| Многошаговая ремедиация | **saga** с компенсациями | при сбое на шаге N откат шагов 1…N-1 (вернуть политику бакета, SG) |
| Повторная проверка после фикса | **watch** как в MAX: timer + проверка по API AWS, а не по слову модели | «через 15 минут проверь, что бакет больше не публичный» |
| Алерты (GuardDuty / EventBridge) | **signal** в уже идущий workflow инцидента, а не новый workflow | дедупликация по детерминированному WorkflowId (`incident-<account>-<resource>`), как `rca-auto-…` |
| Лимиты на API LLM/AWS | **sliding window** / ограничение параллельных child | не упереться в квоты клиента и модели |

Начну с fan-out аудита плюс human-in-the-loop для ремедиации: это сразу даёт разовый отчёт и безопасный путь к 24/7.

---

## 4. Что пришлось чинить (chart рассчитан на Claude)

Все изменения сделаны в кластере, без правки репо abox. Их нужно учитывать при повторном `make run`.

| # | Проблема | Причина | Решение |
|---|---|---|---|
| 1 | `make run`: `kubectl wait helmrelease --all` timeout | ждёт HR последовательно; застрял на alwayson, остальные помечены timeout, хотя были Ready | разобраться с alwayson (п. 2), остальные HR в порядке |
| 2 | Pod alwayson: `CreateContainerConfigError: configmap "alwayson-anthropic" not found` | seed создаёт ConfigMap только из `ids.env` (Anthropic Workload Identity Federation) | dummy ConfigMap `alwayson/alwayson-anthropic` (`ANTHROPIC_RULE/ORG/ACCOUNT/WORKSPACE=none`) |
| 3 | Лидер: `anthropic token exchange: 400 federation_rule_id ... prefix fdrl_` | `durable.model: claude-haiku-5-5`, `isClaude(model)` выбирает Anthropic путь | `spec.values.durable.model=gemini-3.5-flash-lite` (ADK Gemini) |
| 4 | Патч модели откатывался | Flux Kustomization `releases` (interval 2m) возвращает spec HelmRelease | аннотация `kustomize.toolkit.fluxcd.io/reconcile=disabled` на HR, потом патч; через 240 s всё ещё Gemini, Helm revision 4 |
| 5 | Споты FAILED: `resolve model "gemini-3.5-flash-lite": api key is required for Google AI backend` | AX Gateway `alwayson-agent` имеет egress только на `api.anthropic.com`; в шаблоне спота нет `GEMINI_API_KEY` | `lab5/agent-gateway.yaml`: egress на `generativelanguage.googleapis.com` с `x-goog-api-key` из `ate-secret://…/alwayson-gemini/GEMINI_API_KEY`; `lab5/agent-task.yaml`: `GEMINI_API_KEY=replaced-by-egress`; рестарт лидера |
| 6 | Port-forward рвётся после рестарта пода | `kubectl port-forward` привязан к поду | снова `make ui` |

![spot failed](lab5/01-spot-failed-no-gemini-key.png)
![gateway gemini](lab5/02-ax-gateway-gemini-egress.png)

Ключ Gemini внутрь актора не попадает: в env стоит `replaced-by-egress`, а заголовок подставляет egress-gateway. Это та же модель безопасности, что в лабе 4.

### Известные проблемы, на результат не влияют

- `make run` пишет `memory keys not made`, хотя ключи x-ray созданы: ошибка следует из timeout rollout'а (п. 1).
- x-ray `remember … attrs must be "key=value,key=value"`: запятая внутри значения атрибута. В ветке alwayson это исправлено, в образ 0.14.5 исправление не попало.
- `skills map "skills" is not registered` в логе лидера.
- Reflection-модель `gemini-3.8-flash`: периодически `503 UNAVAILABLE` / `504 DEADLINE_EXCEEDED` на стороне Google. Первый ReflectionWorkflow упал, следующие COMPLETED.
- `/runway/RUNWAYML_API_SECRET` отсутствует, поэтому видео-звонок отключён.
- Ответ модели «Enabled a watch» на первый взгляд выглядел как утверждение без доказательства. Проверка по Temporal (Input, история таймеров и сигналов) показала, что вызов был реальным. Вывод: результат проверяем в Temporal и ego, а не по тексту чата.

## Файлы

- `lab5/agent-gateway.yaml` — AX Gateway с egress на Gemini
- `lab5/agent-task.yaml` — шаблон спота с `GEMINI_API_KEY=replaced-by-egress`
- `lab5/*.png` — скриншоты
