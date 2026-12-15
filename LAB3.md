# Lab 3: удалённая мультитенантная память для always-on агента (x-ray в abox)

Курс Fwdays «Always-on Agents», лабораторная 3 (лекция 4.12, «Память»).

## Итог

- abox (ветка `kagent-1.0`) развёрнут локально на kind (Ubuntu, 8 CPU / 31 GB). x-ray 2.12 работает в режиме `-require-token`.
- Мультитенантность настроена двумя MCP-вызовами на `/mcp/admin`: `tenant_create alwayson` и `agent_create alwayson tenants=alwayson ttl=30d`.
- alwayson (наш форк из лабы 2) переведён на удалённую память двумя параметрами: `--mcp-server=xray=…/mcp/t/alwayson` и `MCP_XRAY_TOKEN`.
- Проверены remember → recall → forget, общая память двух клиентов и изоляция тенантов.

## 1. Развёртывание abox

```bash
git clone -b kagent-1.0 https://github.com/den-vasyliev/abox.git && cd abox
make run          # OpenTofu → kind (3 ноды, k8s 1.37) → Flux Operator → OCI releases-kagent-1.0 → seed.sh
```

**Проблема:** `tofu apply` 10 минут ждал Job `flux-operator-bootstrap` и упал с ошибкой `timed out waiting for the condition`.

**Диагностика:**
1. Ноды в `Ready`, egress в порядке. Но в `flux-system` пусто.
2. Лог Job в неймспейсе `flux-operator-bootstrap` показал: `dial tcp 10.96.0.1:443: i/o timeout`, то есть под не достаёт до API через ClusterIP.
3. Запрос `curl` с `abox-worker2` к `abox-control-plane:6443` напрямую проходит, а через `10.96.0.1` нет. Значит, сломан kube-proxy.
4. `kube-proxy` на обоих воркерах в CrashLoopBackOff: `fsnotify watcher init: too many open files`.

**Причина:** `fs.inotify.max_user_instances=128`. Это известная проблема kind на Linux: каждая нода — контейнер со своими kubelet, kube-proxy и containerd, а inotify-инстансы общие на хост. Здесь рядом жил ещё один кластер из лабы 2, плюс IDE.

**Исправление:**
```bash
printf 'fs.inotify.max_user_instances = 512\nfs.inotify.max_user_watches = 524288\n' | sudo tee /etc/sysctl.d/99-kind-inotify.conf
sudo sysctl --system
kubectl -n kube-system delete pod -l k8s-app=kube-proxy
make run          # повтор: Job отработал за 51 с, Flux раскатил релизы
```

**Ещё одна проблема в релизе abox (не в нашей конфигурации):** HelmRelease `ego` не ставится, потому что чарта `oci://ghcr.io/triageagent-dev/charts/ego:0.8.3` нет в реестре (`not found`). Для лабы 3 ego не нужен.

## 2. Аутентификация x-ray и мультитенантность

x-ray запускается с `-store=cells -require-token`. При первом старте он печатает токен агента `admin` **один раз** и хранит только его хеш. Мы сразу забрали токен в файл `chmod 600` вне репозитория и на экран его не выводили.

Подключение к x-ray: `kubectl -n xray port-forward svc/xray 8085:80`. MCP-клиент на curl лежит в `lab3/mcp.sh` (initialize → initialized → tools/list | tools/call, токен берётся из `$TOKEN`).

| Проверка | Результат |
|---|---|
| `/mcp/admin` без токена | `401` |
| `/mcp/admin` с токеном admin | 11 тулов: `tenant_*`, `agent_*` |
| **Вызов 1:** `tenant_create {"tenant":"alwayson"}` | `endpoint: /mcp/t/alwayson` |
| **Вызов 2:** `agent_create {"agent":"alwayson","tenants":"alwayson","ttl":"30d"}` | токен показан один раз, сохранён в файл, `expires 2027-01-14` |
| токен alwayson → `/mcp/t/alwayson` | 13 тулов памяти (`remember`, `recall`, `forget`, `search_graph`…) |
| токен alwayson → `/mcp/admin` | `401`: агент не админ (least privilege) |

## 3. Агент на удалённой памяти: два параметра

```bash
source ~/.gemini-key && source ~/.xray-alwayson-token     # MCP_XRAY_TOKEN
./bin/alwayson --context kind-abox --namespace shop --workspace=abox \
  --gemini --chat-model=gemini-3.5-flash-lite --chat-max-turns=12 --reflection=false \
  --mcp-listen :8091 \
  --mcp-server=xray=http://127.0.0.1:8085/mcp/t/alwayson \
  --chat-prompt-seed=docs/chat-system-prompt.md --daily-cost-limit 1 --log-level debug
```

alwayson сам подставляет `Authorization: Bearer` из переменной `MCP_<ИМЯ>_TOKEN`. В abox та же пара параметров прописана в `alwayson/standalone/deployment.yaml` (адрес `…svc.cluster.local/mcp/t/alwayson` и Secret `alwayson-xray`).

В логе:
- `mcp server connected server=xray tools=[forget, …, remember, …]`;
- `synced chat system prompt into x-ray memory`. Это первая ячейка в удалённом тенанте.

## 4. Управление памятью

Память типизирована атрибутами (по мотивам CoALA): `type=fact|pattern|concern`, `about=<сущность>`. У каждой записи свой TTL.

| Операция | Что сделали | Результат |
|---|---|---|
| remember | fact `atecontroller-tag` (7d), pattern `imagepull-pattern` (30d), concern `ego-chart-missing` (24h) | `map: mem.alwayson`, `at`/`expires` проставлены сервером |
| recall (семантика) | «which image version should atecontroller use» | ранг: `atecontroller-tag` → `imagepull-pattern` → `ego-chart-missing` → системный промпт |
| recall из агента | чат alwayson: «Что ты помнишь про atecontroller…» | агент через `recall_memory` нашёл записи, сделанные **другим клиентом** (curl), и собрал ответ из факта и паттерна. Сам пометил их как «непроверенная запись» |
| forget | `forget qn=mem.alwayson//memory/…-ego-chart-missing…` | повторный recall: 0 совпадений |
| изоляция | тенант `sandbox` + агент `probe` (24h) | `probe` → `/mcp/t/alwayson`: `401`; поиск в своём `sandbox`: 0 записей alwayson |

Скриншот ответа чата: `lab3/chat-recall.png`.

## Находки

1. **В режиме тенантов память лежит в map `mem.<tenant>`, а не в `session`.** alwayson по умолчанию ищет историю в `--xray-memory-map=session`, поэтому в логе `no maps registered`, а дедупликация по памяти не работает. Нужно запускать с `--xray-memory-map=mem.alwayson`. В `alwayson/standalone/deployment.yaml` abox этого флага тоже нет, это кандидат на исправление в лабе 4.
2. **Без каталога сервисов в тенанте** пайплайн отбрасывает события как шум (`service not found, dropping as noise`). Каталог (`--xray-map`, в abox это `trial-triage-services`) нужно загрузить в тенант отдельно.
3. **Защита от отравления памяти.** У `remember` намеренно нет параметра `map`: агент пишет только в свою map заметок и не может подмешать текст в каталог или граф кода (комментарий в `internal/codegraph/mcpserver/remember.go`).
4. **Гигиена токенов.** Админ-токен выдаётся один раз и хранится только хешем. Агентские токены имеют TTL (`30d`, `24h`) и ротируются через `agent_rotate`. Шлюз abox работает по plain HTTP, поэтому токены годятся только для одной машины.
5. **inotify-лимиты** обязательны для нескольких kind-кластеров на одном хосте (см. раздел 1).

## Сравнение с лабой 2 (пункт 5 задания)

| | Лаба 2: локальный x-ray | Лаба 3: x-ray в abox |
|---|---|---|
| Доступ | без авторизации, `127.0.0.1:8084` | bearer-токен на каждый запрос, отдельный токен на агента |
| Изоляция | одна общая память | тенант на агента, гранты, `401` на чужое |
| Хранение | `.gob.gz` снапшоты на диске | `MemoryCell` CRD в кластере (`-store=cells`) |
| Каталог сервисов | наш `shop-services.json` | нужно загрузить в тенант отдельно |
| Срок жизни записей | по умолчанию | TTL на каждую запись, задаёт агент |
