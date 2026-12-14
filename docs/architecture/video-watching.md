# Video Watching (просмотр YouTube)

Инструмент `watch_video` смотрит YouTube-ролик по ссылке и возвращает модели
чата конспект: о чём ролик, шаги с таймкодами, все числа дословно и ответ на
вопрос пользователя. Конспект сохраняется артефактом, поэтому уточнения по тому
же ролику не требуют нового просмотра.

## Поток

```mermaid
sequenceDiagram
    participant LLM as Laplace (chat)
    participant Tool as watch_video
    participant ST as Storage / artifacts
    participant G as Gemini (video_url)

    LLM->>Tool: watch_video(url, question?, rewatch?)
    Tool->>Tool: parseYouTubeURL → video id, канонический URL
    alt rewatch=false и конспект есть
        Tool->>ST: GetArtifacts(original_name = youtube_<id>*)
        ST-->>Tool: сохранённые части
        Tool-->>LLM: «SAVED notes» + подсказка про rewatch
    else
        Tool->>G: TextPart(промпт) + VideoURLPart(watch?v=<id>)
        G-->>Tool: конспект
        Tool->>ST: SaveFile + артефакт document/text/markdown (state=pending)
        Tool-->>LLM: конспект
    end
```

- **Ссылки.** Принимаются `watch?v=`, `youtu.be/`, `shorts/`, `live/`, `embed/`
  на хостах `www.`/`m.`/`music.`/`youtube-nocookie.com`. Трекинговые параметры
  (`si`, `is`, …) отбрасываются, в модель уходит канонический
  `https://www.youtube.com/watch?v=<id>`. `t=`/`start=` становится подсказкой
  таймкода в промпте: обрезать ролик через OpenRouter нельзя.
- **Модель** — модель чата отправителя (`agents.chat` с учётом `user_overrides`).
  Её передаёт `ToolCallContext.ChatModel`. `agents.video_watcher.model` задаёт
  модель явно.
- **Промпт** — `video_watcher.prompt` в локалях: полный конспект или, при
  `rewatch` с вопросом, ответ только на этот вопрос.

## Конспект как артефакт

Результат сохраняется как текстовый артефакт:

| Поле | Значение |
|------|----------|
| `file_type` / `mime_type` | `document` / `text/markdown` |
| `original_name` | `youtube_<id>.md` — полный конспект; `youtube_<id>_<UTC-время>.md` — пересмотр |
| `message_id` | текущее сообщение пользователя (последняя строка истории, если это `user`) |
| `user_context` | канонический URL + вопрос |

Дальше артефакт живёт обычной жизнью: его индексирует extractor, его находят
vector search и reranker, а пока сессия активна, он попадает в кандидаты через
session injection (`GetSessionArtifacts`). Поэтому на уточнение в той же сессии
модель обычно отвечает из конспекта в контексте, даже не вызывая инструмент.

Поиск сохранённого конспекта идёт по `ArtifactFilter.OriginalNamePrefix`. Это
`substr(original_name, 1, n) = ?`, а не `LIKE`: id роликов различаются регистром,
а `LIKE` в SQLite регистр не учитывает и трактует `_` как wildcard. Фильтр, как
и все запросы к артефактам, ограничен `user_id`: конспект одного пользователя
другому не возвращается.

При включённом `privacy_mode` конспект не сохраняется. Ошибка сохранения не
ломает ответ: пользователь получает конспект, просто без кэша.

**Пересмотр.** Если сохранённый конспект не отвечает на вопрос (деталь, момент,
что-то визуальное), модель вызывает `watch_video` с `rewatch=true` и конкретным
`question`. Результат сохраняется отдельной частью. При следующем попадании в
кэш возвращаются все части, от старых к новым (не больше 10).

## Ограничения провайдера

Проверено запросами к OpenRouter (декабрь 2026):

- **Unlisted-ролики** (доступ по ссылке) смотрит только провайдер Vertex
  (`Google`). Google AI Studio отвечает `403 PERMISSION_DENIED`: в Gemini API
  официально поддерживаются только публичные ролики. Дефолтный
  `llm.provider.order: ["Google", "Google AI Studio"]` ставит Vertex первым,
  поэтому unlisted работают, пока Vertex доступен. Это не задокументировано и
  может перестать работать.
- **Приватные и несуществующие** ролики дают тот же 403. Инструмент отвечает
  «ролик закрытый, удалён или ссылка неверна» и запрещает модели искать его
  содержимое через `internet_search`/`read_url`.
- **Цена линейна по длине:** ~100 prompt-токенов на секунду видео, звук включён.
  `media_resolution`, `fps`, `detail` OpenRouter не пробрасывает. Час видео —
  около $0.25 на gemini-3.7-flash и $0.62 на gemini-4-hydrogen, 45–95 с.
  Контекст ограничивает ролик примерно 2.5 часами.

## Ошибки

Ошибки возвращаются модели текстом с инструкцией, как и в `read_url`. Вид
ошибки пишется в атрибут спана `video_watch.error_kind`:

| kind | Когда | Что сказано модели |
|------|-------|--------------------|
| `unavailable` | `PERMISSION_DENIED` (приватный, удалён, unlisted через AI Studio) | честно сказать, не искать обходом |
| `too_long` | превышен контекст | ролик слишком длинный |
| `timeout` | `agents.video_watcher.timeout` (5 мин) | не повторять в этом ответе |
| `upstream` | прочие ошибки провайдера | можно повторить один раз |
| `empty` | модель вернула пустой ответ | честно сказать |
| `not_youtube` | ссылка не на один YouTube-ролик | для страниц есть `read_url` |

`read_url` на YouTube-ссылку не тратит запрос к Firecrawl: если `watch_video`
включён, он отвечает «используй watch_video».

## Наблюдаемость

- **Спан `tool_executor.ExecuteToolCall`:** `video_watch.video_id`,
  `.cache_hit`, `.rewatch`, `.model`, `.provider`, `.prompt_tokens`,
  `.cost_usd`, `.artifact_id`, `.error_kind`.
- **agent_logs, тип `video_watcher`:** страница `/ui/agents/video_watcher`.
  Одна запись на просмотр (токены, стоимость, провайдер) и одна на попадание
  в кэш (без токенов).

## Конфигурация

```yaml
agents:
  video_watcher:
    model: ""        # пусто = модель чата отправителя
    timeout: "5m"

tools:
  - name: "watch_video"
```

Env: `LAPLACED_VIDEO_WATCHER_MODEL`, `LAPLACED_VIDEO_WATCHER_TIMEOUT`.
Сохранение конспектов требует `artifacts.enabled`.

## Связанные документы

- [artifacts-system.md](./artifacts-system.md) — хранение артефактов, extractor
- [flash-reranker.md](./flash-reranker.md) — session-aware injection
- [message-processing-flow.md](./message-processing-flow.md) — набор инструментов
