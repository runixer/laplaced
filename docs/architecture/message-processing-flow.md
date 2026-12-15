# Message Processing Flow

Этот документ описывает полный путь сообщения от получения до ответа и асинхронной обработки памяти.

## Обзор

При получении сообщения бот:
1. Группирует быстрые сообщения в пакет
2. Скачивает файлы (голос, фото, PDF)
3. Собирает контекст: системный промпт + факты + RAG + история
4. Генерирует ответ через LLM (с возможными tool calls)
5. Отправляет ответ в чат (Telegram или Mattermost/Time) — при поддержке транспортом потоково
6. Асинхронно извлекает топики и факты для долгосрочной памяти

> Этот документ описывает поток на примере Telegram. Получение сообщений
> транспортно-специфично (Telegram polling/webhook vs Mattermost WebSocket), но
> всё после нормализации в `IncomingMessage` — общее. См.
> [transports.md](./transports.md).

## Архитектура

### Синхронный путь (пользователь ждёт)

```mermaid
flowchart TB
    subgraph receive["1. Получение"]
        TG["Telegram Update"]
        LP["Long Polling / Webhook"]
        PU["ProcessUpdate()"]
    end

    subgraph group["2. Группировка"]
        MG["MessageGrouper"]
        TW["Таймер turnWait (2s)"]
        GR["Группа готова"]
    end

    subgraph prepare["3. Подготовка"]
        FD["Скачивание файлов<br/>(параллельно)"]
        VC["Voice → Audio"]
        IMG["Photo → Base64"]
        PDF["PDF → Text"]
    end

    subgraph context["4. Контекст (RAG)"]
        EQ["Enrichment Query<br/>(Flash + media)"]
        VS["Vector Search<br/>→ Top-50 candidates"]
        RR["Flash Reranker<br/>(agentic filtering)"]
        CTX["Сборка контекста"]
    end

    subgraph llm["5. LLM Generation"]
        TL["Tool Loop (max 10)"]
        TC["Tool Calls?"]
        TE["Execute Tools"]
        FR["Final Response"]
    end

    subgraph send["6. Отправка"]
        SAN["Sanitize Response"]
        MD["Markdown → HTML"]
        SEND["SendMessage()"]
    end

    TG --> LP --> PU
    PU --> MG --> TW --> GR
    GR --> FD
    FD --> VC & IMG & PDF
    VC & IMG & PDF --> EQ
    EQ --> VS --> RR --> CTX
    CTX --> TL --> TC
    TC -->|Да| TE --> TL
    TC -->|Нет| FR
    FR --> SAN --> MD --> SEND
```

### Асинхронный путь (фоновая обработка)

```mermaid
flowchart TB
    subgraph bg["Background Loop (каждую минуту)"]
        direction TB

        subgraph chunk["Topic Chunking"]
            UM["Unprocessed Messages<br/>(topic_id IS NULL)"]
            CH["Chunk by time/size<br/>(1h gap или 400 msgs)"]
            TE["Extract Topics<br/>(LLM)"]
            EMB["Create Embeddings"]
            SAVE["Save Topics"]
        end

        subgraph facts["Fact Extraction"]
            TF["Topics без facts"]
            PS["ProcessSession()<br/>(LLM)"]
            UPD["Add/Update/Delete Facts"]
            FEMB["Create Fact Embeddings"]
        end
    end

    UM --> CH --> TE --> EMB --> SAVE
    SAVE --> TF --> PS --> UPD --> FEMB
```

### Слои контекста

```mermaid
flowchart LR
    subgraph input["Входные данные"]
        MSG["Текущее сообщение<br/>(text + media)"]
        HIST["История сессии<br/>(recent messages)"]
    end

    subgraph memory["Долгосрочная память"]
        CORE["Core Identity<br/>(важные факты)"]
        RAG["RAG Results<br/>(topics + facts)"]
    end

    subgraph prompt["Финальный контекст"]
        SYS["System Prompt"]
        CTX["Context Messages"]
        CUR["Current Message"]
    end

    CORE --> SYS
    HIST --> CTX
    RAG --> CTX
    MSG --> CUR
```

## Детали этапов

### 1. Получение сообщения

| Режим | Источник | Обработка |
|-------|----------|-----------|
| Telegram Long Polling | `getUpdates()` loop | Синхронный вызов `ProcessUpdate()` |
| Telegram Webhook | HTTP POST `/webhook` | Асинхронный `HandleUpdateAsync()` |
| Mattermost/Time | WebSocket-событие `posted` | `incomingFromMattermost()` |

Любой транспорт нормализует своё нативное обновление в `IncomingMessage` и
передаёт его в общий `HandleIncoming()`.

**Ключевые проверки:**
- Авторизация: статический allowlist либо гейтинг по SSO (см. [transports.md](./transports.md))
- Разрешение `ScopeID` — ключа раздела памяти (для Telegram — детерминированный passthrough)

### 2. Группировка сообщений

**Проблема:** Пользователь часто отправляет несколько сообщений подряд. Нужно дождаться паузы.

**Решение:** `MessageGrouper` с таймером `turnWait` (по умолчанию 2 секунды):

```
Сообщение 1 → [таймер 2s] ← отменяется
Сообщение 2 → [таймер 2s] ← отменяется
Сообщение 3 → [таймер 2s] → ✓ Обработка группы
```

### 3. Скачивание файлов и сохранение артефактов

Файлы скачиваются **параллельно** через `errgroup`:

| Тип | Обработка | Формат для LLM |
|-----|-----------|----------------|
| Voice | Скачивание OGG | `FilePart` (data URL) |
| Photo | Скачивание JPEG | `FilePart` (data URL) |
| PDF/Document | Скачивание | Gemini PDF parser plugin |
| Video Note | Скачивание MP4 | `FilePart` (data URL) |

**Артефакты (v0.6.0):** Все файлы сохраняются как артефакты с:
- Дедупликация по SHA256
- Фоновая обработка через Extractor agent (metadata extraction)
- Индексация для RAG retrieval

**Retry:** Exponential backoff (500ms, 1s, 2s) при ошибках Telegram API.

### 3.5. Эмодзи-реакция (Reactor agent)

После скачивания файлов и загрузки SharedContext запускается **параллельно**
основному потоку (fire-and-forget горутина, latency не добавляет):

1. Reactor agent получает: профиль пользователя, последние 6 сообщений,
   текст сообщения и медиа (голос/фото — multimodal), список разрешённых
   реакций транспорта (`Capabilities.AvailableReactions`).
2. Решает, реагировать ли вообще (по умолчанию — нет) и каким эмодзи.
3. Ответ валидируется против списка транспорта (нормализация U+FE0F,
   `:шорткодов:`); невалидный → реакция молча пропускается.
4. `Transport.SetReaction()` ставит реакцию (Telegram: unicode из
   фиксированного списка Bot API; Mattermost: shortcode).

Конфиг: `agents.reactor` (`enabled`, `model` — наследует `agents.default`).
Логи агента: `/ui/agents/reactor`; спан `reactor.Execute` с атрибутами
`reactor.reacted` / `reactor.emoji` / `reactor.parse_error`.

### 4. Сборка контекста (RAG)

#### Layer 0: Session History
- Последние сообщения с `topic_id IS NULL`
- Лимит: `RAG.MaxContextMessages`

#### Layer 1: Core Identity Facts
- Факты типа `identity` или `importance ≥ 90`
- Всегда включаются в system prompt
- Формируют "личность" бота для данного пользователя

#### Layer 2: RAG Retrieval
1. **Query Enrichment** (опционально)
   - Flash LLM переписывает запрос для лучшего поиска
   - Использует последние 5 сообщений для контекста
   - **Multimodal (v0.4.5):** медиа из сообщения (images, audio) передаётся в enricher

2. **Vector Search**
   - Создаём embedding запроса
   - Cosine similarity по topics, facts, artifacts (v0.6.0)
   - Top-50 кандидатов для reranker

3. **Flash Reranker** (v0.4.1+)
   - Agentic фильтрация: Flash видит 50 summaries (~3K токенов)
   - Tool call `get_topics_content([ids])` для загрузки содержимого
   - Финальный выбор: до 5 топиков, 10 людей, 10 артефактов (v0.6.0)
   - **Multimodal (v0.4.5):** медиа передаётся в reranker
   - **Artifacts (v0.6.0):** артефакты с similarity scores, выбирает релевантные файлы
   - Fallback на vector top-5 при timeout/error

4. **Context Assembly**
   - Topics → загружаем связанные сообщения (или excerpt для больших)
   - Facts → добавляем релевантные факты
   - Artifacts (v0.6.0) → загружаем полное содержимое выбранных файлов (base64)

### 5. LLM Generation (Tool Loop)

```mermaid
sequenceDiagram
    participant Bot
    participant LLM
    participant Tools

    loop Max 10 iterations
        Bot->>LLM: Messages + Tools
        LLM-->>Bot: Response

        alt Has Tool Calls
            Bot->>Tools: Execute
            Tools-->>Bot: Results
            Note over Bot: Add results to messages
        else Final Response
            Note over Bot: Break loop
        end
    end
```

**Доступные инструменты** (основной набор задаётся в секции `tools` конфига;
`send_artifacts` добавляется динамически только в eligible private rich turn):

| Tool | Назначение |
|------|------------|
| `search_history` | RAG поиск по истории (без enrichment) |
| `manage_memory` | Добавление/обновление/удаление фактов |
| `search_people` | Поиск людей в социальном графе (v0.5.1) |
| `manage_people` | Управление профилями людей (v0.5.1) |
| `internet_search` | Веб-поиск (по умолчанию `perplexity/sonar-pro`) |
| `generate_image` | Генерация/редактирование изображений (v0.8.0; см. [image-generation.md](./image-generation.md)) |
| `generate_video` | Генерация коротких роликов (см. [video-generation.md](./video-generation.md)) |
| `watch_video` | Просмотр YouTube-ролика, конспект сохраняется артефактом (см. [video-watching.md](./video-watching.md)) |
| `calculate` | Точный расчёт: короткая программа на Starlark в песочнице (см. [calculator.md](./calculator.md)) |
| `send_artifacts` | Декларативная отправка user-owned артефактов из trusted inventory; private rich V1 |

Вызовы `generate_image` и `generate_video` выполняются **параллельно** (у каждого
свой `max_concurrent`), остальные инструменты — последовательно, т.к. могут менять
общее состояние (память, люди). `send_artifacts` не вызывает транспорт: он
валидирует user ownership и turn-local allowlist, затем возвращает typed
selection в единый финальный delivery plan. Помимо ограничения видимости tool,
executor проверяет независимый runtime capability bit и fail-closed вне private
rich-send turn.

### 6. Отправка ответа

**Стриминг (v0.9.0, по умолчанию вкл.):** если транспорт поддерживает
(`Capabilities.SupportsStreaming` — Telegram да, Mattermost нет), legacy-путь
сразу шлёт плейсхолдер «💭 Думаю…», дописывает в сворачиваемый blockquote строки
статуса и прогрессивно редактирует его по SSE-дельтам. Eligible private rich
turn при отдельном `telegram.rich_messages.draft_streaming_enabled=true`
использует ephemeral `sendRichMessageDraft` с нативным `<tg-thinking>`, а
завершённый ответ отправляет отдельным persistent `sendRichMessage`.
`bot.streaming.enabled` управляет только legacy edit streaming и не включает
rich drafts. Незакрытый Markdown автозакрывается на лету. Дросселирование общее;
`max_buffer_chars` ограничивает только legacy preview, rich draft имеет
отдельный внутренний bounded budget. Подробнее — [streaming.md](./streaming.md)
и [telegram-rich-messages.md](../telegram-rich-messages.md).

Финализация ответа (одинакова для стриминга и one-shot):

1. **Sanitization**
   - Удаление артефактов (`</tool_code>`, `</s>`)
   - Детекция runaway JSON (3+ consecutive blocks)
   - Span attribute: `bot.anomaly.sanitized` (см. секцию Аномалии)

2. **Конвертация**
   - Markdown → allowlisted Rich HTML для eligible приватных Telegram-чатов, legacy HTML
     для остальных Telegram-путей или Markdown как есть для Mattermost — через
     `Renderer` транспорта
   - Rich preflight ограничивает размер/структуру и пакует верхнеуровневые
     блоки в Rich Messages; отдельная физическая строка `###SPLIT###` задаёт
     явную границу, но тот же текст внутри prose/code/table/list/quote не режет
     ответ
   - Каждый `generate_image` задаёт typed `delivery_mode`: `preview` по
     умолчанию, `original` только по явной просьбе об оригинале/файле/отправке
     без сжатия, `preview_and_original` только по явной просьбе об обоих
     вариантах. 2K/4K меняет разрешение, но не presentation; размер файла не
     создаёт автоматический Document sidecar
   - После успешного `generate_image` Laplace детерминированно назначает
     turn-local `MEDIA:n` только generated preview, по порядку tool calls и
     outputs. `original` номера не занимает. Отдельная top-level строка
     `###MEDIA:n[,n...]###` может поставить одну картинку, collage или slideshow
     между текстовыми блоками. Модель выбирает только позицию, порядок и группу;
     artifact lookup, bytes, media IDs и HTML принадлежат приложению
   - MEDIA-layout валидируется атомарно: все доступные номера должны встретиться
     ровно по одному разу. Ошибка, пропуск, дубль, недоступный номер или лимит
     свыше 10 удаляет служебные строки и включает автоматическую gallery сверху
     либо bounded legacy fallback без потери порядка
   - В текущем сообщении app-authored `<current_artifacts>` отделяет IDs для
     `send_artifacts` от automatic bytes для `generate_image`; пользовательский
     текст не может добавить ID в allowlist. Исторические IDs принимаются только
     из доверенного artifact context/canonical app markers. Fresh generated IDs
     этого хода доставляются своим `delivery_mode`, а не повторным
     `send_artifacts`; после завершения tool batch их отдельный allowlist можно
     использовать только как `generate_image` input следующей итерации
   - legacy Telegram использует лимит 4096 UTF-16, а tables/captions
     переразбиваются при переполнении
   - Fallback на plain text при ошибках

3. **Отправка**
   - Reply на оригинальное сообщение
   - Для eligible private rich-send turn единый immutable delivery plan содержит
     packed text, одну или несколько model-directed групп из 1–10 generated
     Photo previews и explicit artifact operations. Generated `original`
     заменяет preview; `preview_and_original` оставляет preview и добавляет
     byte-exact Document. Stored images поддерживают auto/preview/original/both,
     неизобразительные файлы — только auto/original (Document)
   - Rich-пост с preview завершается первым. Все явно запрошенные originals и
     stored selections идут после него в стабильном порядке, потому что
     Telegram Rich Message не имеет Document block. Одна операция плана равна
     одному Bot API request; никакой size threshold не добавляет sidecar
   - До первого persistent request создаётся content-free delivery ledger.
     Только подтверждённый rich-format rejection активирует заранее
     подготовленный legacy suffix; `unknown` останавливает план без resend
   - После подтверждения всех операций одна транзакция сохраняет assistant
     history row, все transport message ID и ordered M:N
     `history_artifact_refs`. Новые generated artifacts получают creator
     history, а повторная отправка stored artifact не меняет его исходный
     `artifacts.message_id`. Поэтому reply reaction на любую часть, альбом или
     Document разрешается к одному logical reply
   - `MEDIA`/`SPLIT` — одноразовый delivery-протокол: его строки не попадают в
     assistant history. Внутренние `artifact:<id>` остаются только в доверенном
     tool/history-контексте и вычищаются из model-authored wire output
   - При старте незавершённые `sending` операции становятся `unknown`, а ещё не
     начатые — `skipped`; они не переигрываются автоматически

### 7. Асинхронная обработка

#### Topic Chunking (каждую минуту)

**Триггеры для создания топика:**
- Пауза ≥ `ChunkInterval` (1 час по умолчанию)
- Накопилось ≥ `MaxChunkSize` сообщений (400)

**Процесс:**
1. LLM извлекает топики (summary + message ranges)
2. Валидация покрытия (все сообщения должны быть в каком-то топике)
3. Создание embeddings для каждого топика
4. Сохранение + обновление `topic_id` у сообщений

#### Fact Extraction (после создания топика)

1. Загрузка сообщений топика
2. LLM извлекает факты (add/update/delete)
3. Создание embeddings для новых/обновлённых фактов
4. Применение изменений к БД

## Метрики

### Per-message breakdown (v0.3.8+)

| Компонент | Метрика | Описание |
|-----------|---------|----------|
| File Download | `file_download_duration_seconds` | Суммарное время скачивания файлов |
| RAG | `rag_latency_seconds{source="auto"}` | Сборка контекста (без tool calls) |
| LLM Total | `message_llm_duration_seconds` | Сумма всех LLM вызовов |
| Tool Execution | `message_tool_duration_seconds` | Сумма выполнения всех tools |
| Telegram Send | `message_telegram_duration_seconds` | Сумма отправки сообщений |

### Аномалии

Аномалии живут как span-атрибуты на корневом `bot.processMessageGroup`,
не как Prometheus counter'ы — TraceQL даёт и счёт, и сам трейс с
контекстом. Один общий префикс `bot.anomaly.*` для фильтрации:
`{ span.bot.anomaly.echo_user_message=true }`,
`{ span.bot.anomaly.empty_response=true }` и т.д.

| Span attribute | Описание |
|---|---|
| `bot.anomaly.empty_response` | Финальный completion пуст (после sanitize). Юзеру отправлен локализованный fallback `bot.empty_response`. Включает retries-exhausted путь. |
| `bot.anomaly.sanitized` | `SanitizeLLMResponse` срезал артефакты галлюцинации. Сопровождается событием `bot.anomaly.sanitized_from` с оригинальным (грязным) текстом — гейтится `trace_content` toggle'ом. |
| `bot.anomaly.false_disclaimer` | Модель сказала «не могу прочитать файл», но всё равно выдала >300 символов осмысленного ответа. Только при `hasCurrentMedia=true`. Сопровождается `bot.anomaly.disclaimer_phrase`. |
| `bot.anomaly.echo_user_message` | Gemini-style degenerate echo: completion дословно совпадает с последним user-сообщением (≥30 символов, после strip'а voice-quote). Сопровождается `bot.anomaly.echo_output_tokens`. |
| `bot.anomaly.fabricated_url` | Модель вставила ссылку, чей URL не вернул ни один поиск этого хода; citation guard развернул её в обычный текст. Сопровождается `bot.anomaly.fabricated_url_count` и событием `bot.anomaly.fabricated_urls` (список URL, гейтится `trace_content`). |
| `bot.anomaly.safety_blocked` | Провайдер отклонил запрос по контент-политике (Gemini `PROHIBITED_CONTENT`/`RECITATION` и т.п. — класс `safety`). Юзеру отправлен `bot.safety_blocked` вместо молчания. Ставится на корневом спане (низкоуровневый `error.upstream_kind="safety"` уже есть на `llm.CreateChatCompletion`); приложенные файлы видно в событии `laplace.media_parts`. |
| `bot.anomaly.voice_quote_overlong` | В цитате расшифровки (`> 🎤 …`) больше слов, чем помещается в приложенное аудио: больше `4 × секунды + 8` при длительности, которую сообщил транспорт. Честная очищенная речь — до ~3 слов/с, так что это признак, что модель не расслышала голосовое и сочинила цитату. Сопровождается `bot.anomaly.voice_quote_words` и `bot.anomaly.voice_seconds`. Ловит только раздутые выдумки; выдуманная цитата правдоподобной длины так не видна. |

## Ключевые паттерны

### Dependency Injection

Все сервисы получают зависимости через конструкторы:

```go
func NewBot(
    api TelegramAPI,
    orClient llm.Client,
    messageRepo MessageRepository,
    ragService RAGService,
    // ...
) *Bot
```

Никаких глобальных переменных.

### Context Propagation

`context.Context` передаётся во все I/O операции:

```go
func (b *Bot) processMessageGroup(ctx context.Context, group *MessageGroup) {
    shutdownSafeCtx := context.WithoutCancel(ctx)  // Для graceful shutdown

    _, _, err := b.buildContext(shutdownSafeCtx, userID, ...)
    resp, err := b.orClient.CreateChatCompletion(shutdownSafeCtx, req)
}
```

### Error Wrapping

Все ошибки оборачиваются с контекстом:

```go
if err != nil {
    return nil, fmt.Errorf("failed to build context for user %d: %w", userID, err)
}
```

## Связанные документы

- [transports.md](./transports.md) — абстракция транспорта (Telegram / Mattermost), ScopeID, доступ
- [streaming.md](./streaming.md) — потоковые ответы с лентой размышлений
- [image-generation.md](./image-generation.md) — генерация и редактирование изображений
- [reactor.md](./reactor.md) — эмодзи-реакции
- [observability.md](./observability.md) — трассировка OpenTelemetry и аномалии
- [flash-reranker.md](./flash-reranker.md) — agentic-реранкинг RAG-кандидатов
- [graceful-shutdown.md](./graceful-shutdown.md) — корректное завершение при shutdown
- [embedding-storage.md](./embedding-storage.md) — хранение и поиск embeddings
- [telegram-html-rendering.md](./telegram-html-rendering.md) — конвертация Markdown → HTML
