# Lab 2 — alwayson + k8s/GitHub MCP: правильный образ `atecontroller`

Курс Fwdays «Always-on Agents», лабораторная 2.

**Ответ агента:** `ghcr.io/agent-substrate/substrate/atecontroller:v1.0.1`.
Это последний стабильный релиз. `v1.1.0-rc.1..3` — пре-релизы, `v1.0.9` не существует.

## Стенд

- kind-кластер `kind-alwayson-lab`, namespace `shop`: redis, api, payments, frontend, atecontroller.
- `atecontroller` намеренно сломан: образ `ghcr.io/agent-substrate/substrate/atecontroller:v1.0.9`, под в `ErrImagePull` / `ImagePullBackOff`.
- x-ray: каталог сервисов `lab2/shop-services.json` (blast_radius atecontroller = 0.7) и память `session`. Эмбеддинги — Ollama `nomic-embed-text`, 256 измерений.
- alwayson с ветки `chat-max-turns` этого репозитория.
- Модели Gemini (бесплатный тариф):
  - чат — `gemini-3.5-flash-lite`;
  - System 1 — `gemini-decision-1`;
  - reflection выключен, его дневная квота исчерпана.

## MCP-серверы (все read-only)

| Сервер | Транспорт | Разрешённые инструменты |
|---|---|---|
| xray | Streamable HTTP `127.0.0.1:8084` | все |
| k8s | stdio `npx kubernetes-mcp-server` с `mcp/k8s.toml` (`read_only = true`) | `events_list, pods_*, resources_*, namespaces_list` |
| github | `https://api.githubcopilot.com/mcp/x/repos/readonly`, fine-grained PAT (public, read-only) из `MCP_GITHUB_TOKEN` | `get_latest_release, list_releases, list_tags, get_release_by_tag, get_tag, get_file_contents, search_repositories` |

Записывающих инструментов агент не видит ни в k8s, ни в GitHub.

## Запуск

```bash
source ~/.gemini-key && source ~/.github-mcp-token   # секреты вне репозитория, chmod 600
./bin/alwayson --context kind-alwayson-lab --namespace shop --gemini \
  --chat-model=gemini-3.5-flash-lite --chat-max-turns=12 --reflection=false \
  --mcp-listen :8091 \
  --mcp-server=xray=http://127.0.0.1:8084 \
  --mcp-server="k8s=cmd:npx -y kubernetes-mcp-server@latest --config $HOME/lab/alwayson/mcp/k8s.toml" \
  --mcp-server=github=https://api.githubcopilot.com/mcp/x/repos/readonly \
  --github-allow-owner=triageagent-dev --github-allow-owner=agent-substrate \
  --mcp-allow-tools=k8s=events_list,pods_*,resources_*,namespaces_list \
  --mcp-allow-tools=github=get_latest_release,list_releases,list_tags,get_release_by_tag,get_tag,get_file_contents,search_repositories \
  --xray-map=shop-services --chat-prompt-seed=docs/chat-system-prompt.md \
  --daily-cost-limit 1 --log-level debug 2>&1 | tee ~/lab/alwayson.log
```

Вопрос в UI-чате:

> Под atecontroller в namespace shop не стартует. Выясни по событиям и Deployment, какой образ не тянется. Затем в GitHub-репозитории agent-substrate/substrate найди правильную версию (релизы и теги) и предложи точную ссылку на образ. В кластере ничего не меняй.

## Траектория агента

Лог: `lab2/chat-trace.log`.

| Ход | Инструмент | Что получил |
|---|---|---|
| 1 | `k8s_resources_get` (Deployment atecontroller) | образ `…/atecontroller:v1.0.9` |
| 2 | `get_events` | `Failed to pull image … v1.0.9: not found` |
| 3 | `github_list_releases` (agent-substrate/substrate) | список релизов; контекст вырос с ~13k до ~211k токенов |
| 4 | `github_list_tags` | v0.0.0…v0.6.0, v1.0.0, v1.0.0-rc.*, v1.0.1, v1.1.0-rc.1..3 |
| 5 | ответ | `v1.0.1` (stable), опционально `v1.1.0-rc.3` |

Скриншот ответа: `lab2/chat-answer.png`.

## Что пришлось найти и исправить

Ниже по порядку — в какие проблемы упирался агент на пути к ответу.

1. **Каталог не находился.** У alwayson фильтр `kind="service"`, а в x-ray сравнение регистрозависимое (`index.go`). Каталог с `"kind":"Service"` давал «service catalog is empty». Исправлено в данных: `kind` записан в нижнем регистре.
2. **Лимит 8 ходов в чате прошит константой.** Ответа нет, в UI ошибка `no answer after 8 model turns`. В коде поля `MaxTurns`/`MaxToolCalls` уже были, но `main.go` их не передавал. Добавлены флаги `--chat-max-turns` и `--chat-max-tool-calls`.
3. **Последний ход чата не заставлял модель ответить.** В reflection-цикле последний ход принудительно завершается (`reflection.go`), в чате такого не было. Сначала инструменты на последнем ходе просто убирались, но Gemini 3 при `functionCall` в истории продолжал вызывать функции. Итоговое решение: декларации инструментов остаются, вызывать их запрещает `FunctionCallingConfig{Mode: NONE}` (новое поле `llm.Request.NoToolCalls`). Добавлен лог каждого хода: `chat model turn turn=N calls=K text=… tools_off=…`.
4. **GitHub owner был прошит в коде.** Gateway пропускал только `triageagent-dev` (`main.go`: `AllowOwners: []string{"triageagent-dev"}`), поэтому все вызовы к `agent-substrate` падали с `github owner "agent-substrate" is not allowed` ещё до запроса в GitHub. Модель ретраила и съедала все ходы. Добавлен повторяемый флаг `--github-allow-owner`. По умолчанию разрешён по-прежнему только `triageagent-dev`, так что защита не ослаблена: нужная организация добавляется явно.
5. **Встроенный лимит токенов в минуту.** `list_releases` возвращает тела release notes, и каждый следующий ход отправляет всю историю целиком. Набралось 248k при лимите `tpm:200000` (`model cap reached limit=tpm`). Повторный запрос после сброса минутного окна прошёл. При необходимости лимит поднимается флагом `--model-limit gemini-3.5-flash-lite=rpm:30,tpm:1000000`.

## Идеи доработок

- **Обрезать большие ответы MCP-инструментов** перед отправкой в модель (лимит байт или выбор полей). Один `list_releases` раздул контекст в 16 раз. Альтернатива — подсказать в системном промпте: «для версий сначала `get_latest_release` / `list_tags`».
- **Восстанавливать открытые issue из x-ray при старте.** Сейчас issue живут в памяти процесса. После рестарта ID начинаются заново, а decision-модель вызывается повторно для каждого.
- **Ретраи на 429 в чате**, как у decision/reflection.
- **Явный контракт `kind`.** Нормализовать регистр или валидировать каталог при `graph servicemap`.
- **Вынести allow-list owner'ов и лимиты чата в документацию** (`docs/flags.md`).

## Безопасность

- Ключ Gemini и GitHub PAT лежат вне репозитория (`~/.gemini-key`, `~/.github-mcp-token`, chmod 600). PAT fine-grained: только public, read-only, срок 7 дней.
- k8s MCP работает в `read_only`, GitHub MCP — `readonly`, плюс allow-list инструментов и owner'ов. Кластер агент не менял.
