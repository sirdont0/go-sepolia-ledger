# Sepolia Ledger — финальное техническое задание v1.0

**Дата:** 17 декабря 2026 г.
**Статус:** проектный норматив реализации и приёмки, не отчёт о готовом ПО.
**Область:** только вариант 3 исходного задания; его требования сведены в [`SPEC.md`](SPEC.md). Полный файл тестового задания не включён в отдельный репозиторий.
**Предыдущие материалы:** [SPEC.md](SPEC.md), [RESEARCH.md](RESEARCH.md). Они сохраняются как исходные требования и обоснование. При конфликте приоритет у оригинального задания, затем у настоящего ТЗ.
**Цель:** учебный стенд уровня production-minded engineering с проверяемыми финансовыми и security-инвариантами, но не промышленный криптодепозитарий и не заявление о сертификации.

## 0. Как пользоваться ТЗ

Требования с идентификаторами R, S, I, T и G обязательны для финальной приёмки, если явно не помечены NEXT. Все этапы выполняются последовательно по зависимости; независимые тесты и анализ можно распараллелить. Не переходить к следующему gate при неизвестном состоянии предыдущего. Нельзя снижать защиту, отключать тесты, заменять реальный Sepolia сценарий фикстурами или скрывать отказ ради демонстрации. Изменение требований оформлять ADR с причиной, альтернативами, рисками и обновлёнными проверками. Числа таймаутов и SLO ниже — начальные инженерные бюджеты, а не измеренный SLA. Версии инструментов фиксируются после проверок совместимости и актуальных advisories, не на основании только номера из исследовательской записки.

### 0.1. Обязательные результаты

1. Исходный код одного Go-сервиса и простого интерфейса.
2. PostgreSQL с миграциями, durable journal, durable checkpoint, разграничением прав, проверяемыми инвариантами.
3. Автоматический scanner Ethereum Sepolia без ручного ввода tx hash.
4. Реальные два перевода 0.01 и 0.02 Sepolia ETH, результаты и воспроизведение.
5. Набор unit, RPC contract, DB integration, security, concurrency, failure/recovery, reconciliation и E2E tests.
6. Однокомандный запуск и однокомандная автоматическая проверка; README, ADR, threat model, test traceability, runbook, evidence, короткий фактический AI report.

### 0.2. Решения, принятые по итогам исследования

| ADR | Решение | Альтернатива и причина отказа |
|---|---|---|
| 001 | Go modular monolith | Микросервисы, Kafka, Redis и Kubernetes не улучшают атомарность одной DB-транзакции |
| 002 | PostgreSQL + pgx/v5 | SQLite требует дополнительных решений для точности и прав; TigerBeetle создаёт второй transaction boundary |
| 003 | Последовательный finalized polling | WS требует backfill; eth_getLogs не покрывает все прямые ETH переводы; balance не содержит identity операций |
| 004 | Два RPC, header quorum 2/2 и проверка commitments | Один RPC может ошибаться или подменять согласованный набор данных; фиксированное N подтверждений не эквивалентно финальности |
| 005 | Точная целочисленная сумма wei, immutable double-entry | Float, int64, mutable balance и ручные начисления неприемлемы |
| 006 | Блок + deposits + postings + orders + checkpoint в одном commit | Раздельные commits дают дополнительные промежуточные состояния и сложности восстановления |
| 007 | Одна DB-сериализация mutators; constrained DB routines и отдельные runtime credentials | Один общий owner credential даёт слишком широкие права; раздельные сервисы избыточны |
| 008 | Server-rendered HTML + локальный JS | SPA и сборка node не нужны для одной формы и списка |
| 009 | Fail closed, durable integrity halt, read-only reconciliation | Автоматический сброс cursor/ledger скрывает нарушение целостности |
| 010 | Local-only deployment, нет wallet keys | Авторизация клиента и custody/signing вне задания; не имитировать production custody |

## 1. Бизнес-требования и границы

| ID | Требование |
|---|---|
| R01 | Один выделенный адрес получателя, Ethereum Sepolia L1 (chain ID 11155111), один нативный актив ETH |
| R02 | Через UI активируется одно поручение на ровно 0.01 ETH; одновременно максимум одно active |
| R03 | Первый успешный прямой перевод 0.01 после активации обнаруживается автоматически; поручение closed; client 0.01, unrecognized 0 |
| R04 | После закрытия, без нового поручения, второй прямой перевод 0.02 отражается только как unrecognized; client остаётся 0.01 |
| R05 | Повтор блока, события, запроса, перезапуск, параллельный worker и потеря ACK commit не увеличивают баланс дважды |
| R06 | Failed, zero-value, self-transfer, contract creation и чужой recipient не образуют принятых поступлений |
| R07 | Hash появляется в API/UI только после самостоятельного обнаружения и атомарного commit; ссылка ведёт на Sepolia explorer |
| R08 | На одном экране адрес, статус поручения, оба остатка, история обнаруженных поступлений и состояние синхронизации |
| R09 | Состояние survives normal restart; никаких неявных reset/rewind, manual credit, import tx hash |
| R10 | Два реальных перевода сделаны внешним тестовым кошельком; фикстуры используются только для автоматических тестов |
| R11 | В README команды запуска/проверок, допущения, альтернативы, результаты, ограничения; AI report соответствует реально выполненной работе |
| R12 | Любой integrity conflict блокирует новое зачисление, а временный сбой не приводит к потере данных или небезопасному fallback |

**Обязательные границы:** только положительный top-level native value на отдельный обычный адрес, не подписывающий исходящих транзакций и EIP-7702 authorizations. Receiver не пополнять заранее, включая faucet. Сервис не хранит и не принимает private key/seed, не отправляет, не подписывает, не предоставляет произвольный RPC proxy. За рамками mainnet, ERC-20, internal transfers, traces, net balance wallet accounting, gas, withdrawals, reorg rollback, промышленный индексатор, KYC, клиентская IAM, другие варианты задания.

Сумма и адрес не доказывают личность отправителя. Это условная модель учебного matching, а не универсальный механизм идентификации платежа. Операции до initial anchor не входят в журнал. Никаких обещаний о полном учёте баланса адреса, полученного всеми возможными EVM-механизмами. Не присваивать тестовому ETH реальной финансовой стоимости.

## 2. Архитектура и границы доверия

```text
                   untrusted external network
       RPC A (HTTPS)             RPC B (HTTPS)
           |                        |
           +---- verified headers --+
                     |
             read-only chain adapter
                     |
             sequential scanner
                     |
       verify header / tx root / receipt root
                     |
           validated ordered candidates
                     |
        PostgreSQL transaction (scanner role)
        [lock -> block -> deposit/posting ->
         matching -> audit -> cursor -> commit]
                     |
       immutable journal + reconciliation views
                     |
       read snapshot / activation DB routine
                     |
           Go HTTP API (separate DB role)
                     |
        localhost browser (no wallet connection)

     Operator: migration / backup / reconciliation CLI
     External wallet: sends only via wallet, never app
```

Компоненты в одном Go-процессе, разные packages, отдельные pgx pools с минимальными правами. Это logical credential separation, не process isolation; compromise процесса потенциально раскрывает оба runtime credentials. Owner/migration/backup credentials не передаются работающему приложению. UI — доверенный операторский локальный интерфейс, не многопользовательский личный кабинет. Browser, RPC responses и configuration input — данные, подлежащие валидации. Consensus trust, административный доступ ОС/DB и физическая безопасность за пределами гарантий приложения.

### 2.1. Стек и управление версиями

- Go: актуальная поддерживаемая patched ветка; целевая Go 1.27, если подтверждается доступность. Ранее на Mac наблюдался Go 1.24.13; go-ethereum v1.17.11 и pgx/v5 v5.13.0 требуют минимум 1.25.0. Сначала проверить toolchain, совместимость и advisories, зафиксировать точный patch в build/CI, не полагаться на автоустановку.
- Go-Ethereum: официальный ethclient/rpc/core/types/trie/params; v1.17.11 — исследованный кандидат, не утверждённый lock. Поддержка действующих Sepolia forks и всех типовых транзакций обязательна.
- PostgreSQL 18 с текущим security patch; pgx/v5; migrations SQL, инструмент миграций выбирается после проверки pin и atomic DDL. SQL параметры, явные типы, отсутствие ORM в финансовом ядре.
- net/http, html/template, embed, slog, math/big, crypto/rand; минимальный frontend без CDN. Docker Compose, pinned base image digests, Go modules go.sum, отдельно pin tools/CI actions.
- Testcontainers-go или изолированный Compose для DB integration; тесты не используют реальную demo DB. govulncheck, staticcheck, gosec, gitleaks, Trivy, SBOM CycloneDX/SPDX, по необходимости dependency review. Не устанавливать ненужные сетевые инструменты в runtime image.

### 2.2. Структура репозитория

```text
task-3-sepolia-ledger/
  cmd/ledger/                  # composition root, lifecycle
  cmd/ledgerctl/               # read-only verify/reconcile; operator actions
  internal/config/             # strict config and secrets validation
  internal/chain/              # read-only RPC, raw decode, commitments
  internal/scanner/            # state machine, finalized quorum, retry
  internal/domain/             # amount, address, deposit/order types
  internal/ledger/             # application service; explicit DB contracts
  internal/postgres/           # pgx adapters, DB error mapping
  internal/httpapi/            # routing, middleware, snapshots
  internal/httpapi/web/        # embedded template, JS, CSS
  internal/observability/      # audit IDs, metrics, error classification
  migrations/                 # schema, roles, routines, invariants
  testdata/rpc/               # synthetic JSON fixtures, provenance
  integration/                # real Postgres and full-stack tests
  docs/adr/                   # decisions and changes
  docs/security/              # threat model, controls, residual risks
  docs/runbook.md             # operational and recovery steps
  docs/test-matrix.md         # R/S/I/G -> T and evidence
  evidence/                   # sanitized real test artifacts
  scripts/                    # pinned checks, backup/restore, demo
  compose.yaml Dockerfile Makefile go.mod go.sum
  .env.example .gitignore .dockerignore README.md
  SPEC.md RESEARCH.md FINAL_SPEC.md
```

Не импортировать postgres из domain, не импортировать HTTP из scanner. Dependency inversion на I/O boundaries. Repo API не предоставляет IncrementBalance/SetBalance/ForceCursor. DB routines — authoritative atomic matching state machine; Go проверяет цепочку и доменные типы, вызывает атомарный command. Не поддерживать две независимо мутирующие реализации matching; reference model для тестов допустима.

```text
ChainReader: Identity, Header(height|tag), FullBlock(height),
             BlockReceipts(height/hash), Receipt(hash), CodeAt(address, anchor)
Quorum:      ConfirmFinalizedRange(cursor), AgreeHeader(height)
Verifier:    ValidateBlock(anchor, fullBlock, verifiedHeader) -> VerifiedBlock
Repository:  Initialize, ReadCursor, ApplyBlock(expectedCursor, verifiedBlock),
             ActivateOrder(idempotencyKey, activationAnchor), ReadSnapshot,
             LatchIntegrityFailure
VerifierCLI: Reconcile(read-only snapshot), VerifyChainRange(read-only)
```

Interfaces конкретизируются в Go с context.Context, immutable/copy-safe values и typed errors; VerifiedBlock создаётся только после verifier success, не из HTTP request. ChainReader не содержит Sign/Send/RawCall общего назначения.

## 3. Сеть и достоверность входа

### 3.1. Проверенные исходные данные

17.12.2026 ранее оба RPC успешно ответили на chain ID, latest/safe/finalized, полный блок и receipt. Дополнительно при подготовке этого ТЗ отправлены read-only запросы на **оба** публичных RPC:
- https://ethereum-sepolia-rpc.publicnode.com
- https://sepolia.drpc.org

**Текущая эксплуатационная конфигурация после восстановления 28.12.2026:** RPC-A — PublicNode (`https://ethereum-sepolia-rpc.publicnode.com`), RPC-B — Tenderly Sepolia (`https://sepolia.gateway.tenderly.co`). dRPC остаётся допустимым allowlisted endpoint, но больше не используется по умолчанию: на историческом диапазоне он временно не возвращал отдельные заголовки, из-за чего полный `verify-chain` не мог завершиться. Полная проверка после переключения RPC-B прошла для 4 319 сохранённых finalized-блоков.

Оба вернули chain ID 0xaa36a7, genesis hash 0x25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9 и один finalized block 12357385:
- hash: 0xfcb93beb57a9ad7160e0ccfc0bd757e22a11ea22b216320dfdfe22ca2534e968
- transactionsRoot: 0x67943d73e4902f312509f2f875d5112b003da6094f6c49ca69c7fd9b2d442eac
- receiptsRoot: 0xddc7a30622ad8645f231ff5c7687602bf72bfe4a23e43c1c01a65a70b7bd053e
- 71 tx и 71 receipt через eth_getBlockReceipts; количество, порядок, transactionHash, transactionIndex и blockHash совпали на обоих endpoints.

Это наблюдение доступности методов и совпадения полей, **не локальное вычисление trie roots и не доказательство финальности**. Не считать двух операторов независимыми на уровне backend без проверки. Не использовать эти публичные хэши в качестве входов будущего deposit processor. Закрепить genesis дополнительно по официальной конфигурации go-ethereum (params Sepolia genesis/config), а не только по RPC. Доступность, quotas и финальность могут измениться. В предыдущем снимке разница latest–finalized была 18:24; не считать это SLA.

### 3.2. Initial anchor и неизменяемая identity

S01. При старте проверить у обоих RPC chain ID и genesis hash по зафиксированной ожидаемой identity. Запретить mainnet и любые неподдерживаемые URL/chain/asset. Адрес 0x + ровно 40 hex, декодировать в 20 bytes (не принимать молчаливое padding/truncation), nonzero; если mixed case — проверить checksum EIP-55.

Для чистой DB оператор явно выбирает initial anchor, общий finalized блок на min(finalized heights). Переводы ещё не сделаны. Записать в singleton state chain_id, genesis, recipient, finality_policy, anchor_number/hash, cursor_number/hash; первый обрабатываемый блок = anchor+1. Повторный запуск никогда не выбирает новый anchor. Настройку получателя/сети после первого init изменять запрещено. Миграция или отдельный новый стенд — явное действие оператора, не API.

Проверить receiver code empty на anchor, отсутствие делегирования и исходящих операций в наблюдаемой истории (см. 3.5). Receiver — новый тестовый адрес, который никто не использует для отправки/authorization; это операционное допущение, которое нельзя вывести только из chain ID. Проверка code на блоке не доказывает отсутствие кратковременного изменения внутри блока.

S02. На restart сверить сохранённый cursor hash, anchor hash, persisted identity у двух RPC; проверить journal reconciliation; если head отстаёт от cursor — WAIT, не rewind; если hash расходится на общей finalized высоте — halt. DB schema version и grants обязаны совпадать с ожидаемыми.

Reconciliation также обязана проверять ровно одну запись `LEDGER_INITIALIZED`, совпадающую с durable chain ID, recipient и initial anchor; для каждого order — соответствие `activation_height = max(provider_a_height, provider_b_height)`, разницу provider heights не более восьми блоков и правильный `activation_source`; содержимое единственного `ORDER_ACTIVATED` audit event должно совпадать с order (hash, source, provider heights, amount и observed timestamp). Отсутствие, дубликат или изменение критических полей — integrity invariant failure, а не warning.

### 3.3. Finalized quorum

S03. Poll только finalized для денежных операций. Получить с двух RPC актуальные headers finalized; если один unavailable — scanner DEGRADED/WAIT, не кредитовать через единственный источник. Граница H=min(hA,hB). На H запросить header по номеру у обоих; вычислить header hash из декодированных полей поддерживаемой fork-версии; сравнить с заявленным hash и между источниками. Не сравнивать хэши разных высот.

Для каждой высоты h от cursor+1 до H:
1. Получить header h у двух провайдеров, убедиться в совпадении вычисленного hash и в том, что h <= обоих ранее зафиксированных finalized heights. Не использовать иной fork от stale response.
2. Проверить h, parent hash относительно локального cursor, уникальный block hash и корректность timestamp/типов. Header disagreement на действительно общей finalized высоте повторить один раз с fresh bounded запросом для исключения transient corruption; при подтверждённом конфликте — durable HALTED. Ошибка транспорта — WAIT.
3. Получить full block h с одного источника. Сопоставить вычисленный header hash с agreed header. Пересчитать transactions trie root и сравнить с agreed header.TxHash. Использовать официальную реализацию types.DeriveSha/актуальный API go-ethereum и trie.NewStackTrie; не писать собственный RLP/MPT. Проверка root обязательна и для пустых блоков — иначе возможно скрыть все поступления.
4. Обработать блок строго в исходном transaction index order. Перед сохранением сверить текущий expected cursor в DB. При потере/ошибке DB ACK перечитать cursor и журнал. В случае другой согласованной записи повторно сверить идентичность.
5. Обновить checkpoint только в той же транзакции, что журнал блока. Не перескакивать за H. Следующий цикл обновляет H.

Сверка двух источников по каждому header — сознательная цена повышенной безопасности при низкой нагрузке одного адреса. Доверие к их совместной истории остаётся допущением; для production нужен собственный валидирующий EL/CL или light-client trust anchor. При задержке финальности остановка начислений корректна; HTTP показывает sync lag, не выдаёт pending за credit. safe/latest не используются для начисления, но могут использоваться для health и активации. Для активации выбирается максимальная высота двух latest heads, после чего оба RPC обязаны вернуть одинаковый numbered header на этой высоте; его вычисленный hash должен совпасть с hash исходного latest-сэмпла. Расхождение, изменение head между запросами или отставание второго RPC блокируют новую активацию. Нельзя автоматически переключить ledger на safe/latest.

### 3.4. Проверка receipt и кандидатов

S04. При наличии потенциального входящего перевода в блоке получить **все receipts** для этого блока через eth_getBlockReceipts (проверено на обоих провайдерах). Если метод недоступен, допускается ограниченная выборка всех TransactionReceipt в порядке tx с теми же проверками, без ослабления root verification. Лимит concurrency 4, общий budget и retry; при нехватке ресурса WAIT, без продвижения. Проверка root по всем receipts не нужна для блока без кандидатов после проверенного transactions root.

Проверить presence и тип полей JSON до нормализации, особенно status: missing/null не превращаются в 0; неизвестный тип/status, unsupported tx type или decode anomaly — отказ обработки блока. Receipt.status в Sepolia только 0 или 1. Проверить cardinality, порядок, tx hash, block hash/number, transaction index, receipt type, дублирующиеся indices и консистентность consensus encoding. Для каждой позиции пересчитать receipt trie root из ordered consensus receipts, сравнить с agreed header. Metadata receipt не включается в этот root, поэтому соответствие metadata проверять отдельно. Кандидат со status=0 корректно пропускается; RPC error или missing receipt — не failed tx.

При локальной проверке root ошибка означает непригодный ответ, допускается повтор с другого уже согласованного провайдера; при устойчивом конфликте HALTED. Любой валидный root — согласованность с header, не самостоятельное доказательство консенсуса. Тесты должны содержать изменённую amount/recipient, пропущенный tx, изменённый receipt status и подмену metadata при неизменном header.

### 3.5. Правила признания поступления

S05. AcceptedDeposit = tx с:
- проверенным hash (вычисляется из signed typed tx), recipient == configured receiver, to != nil;
- value > 0, bit length <= 256; chain/signature корректны по поддерживаемому signer для высоты/fork, sender recovered из подписанной tx, sender != receiver;
- receipt status == 1, валидные привязки и roots;
- block ∈ agreed finalized range, block_number > initial anchor, индекс исходного блока.

Legacy unprotected tx: не считать malformed только из-за отсутствия embedded chain ID, если она валидна по правилам цепочки; сетевой контекст подтверждён block/header identity. Не полагаться на RPC from как доказательство. Отдельно отклонять malformed signed data.

При наблюдении исходящей tx receiver или авторизации EIP-7702, восстанавливающей receiver как authority, либо ненулевого кода receiver на проверяемом candidate block/parent — нарушение модели passive address; halt и операторская проверка. Проверку поддерживаемых authorizations реализовать по официальному go-ethereum API, не изобретать криптографию. Unsupported format — stop, а не silent skip. Это дополнительная защита scope, не полноценное доказательство отсутствия всех внутренних движений средств. Не учитывать protocol rewards/withdrawals как deposits.

### 3.6. State machine scanner и устойчивость

```text
STARTING -> VERIFYING -> CATCHING_UP -> READY
                  |          |          |
                  +----------+----------+-> DEGRADED/WAIT -> VERIFYING
                  +------------------------> HALTED
                                             |
                                  operator investigation only
```

- STARTING: конфигурация, schema, identity, reconciliation. VERIFYING: fresh quorum и continuity. CATCHING_UP: скан до H. READY: cursor == H и fresh quorum; не означает, что latest уже финализирован.
- DEGRADED: network/429/timeout/DB transient, lagging node, stale head; не принимать activation при stale head/DB failure, не брать unsafe fallback. При восстановлении пройти verification. Во время длинного catch-up периодическое reconciliation выполняется без сброса уже проверенного finalized-header prefix; transient reconciliation failure оставляет процесс DEGRADED. HALTED: verified integrity conflict, неверная identity, invariant mismatch, receiver policy violation, permanent incompatible data. Новые apply и activation запрещены.
- Durable halt хранится в DB; если DB unavailable, latch в памяти и немедленно прекращать mutators, при восстановлении сохранить/перепроверить. Не считать in-memory latch durable. При crash/restart обязательная сверка состояния и chain data; не сбрасывать существующий halt. Устойчивый integrity incident требует отдельного операторского runbook и расследования; не предоставлять unauth resume/reset API.
- Single scanner goroutine, bounded RPC workers, same lock in DB защищает от второго процесса; один незавершённый block pipeline на scanner. Граница commit: после prefetch, до нового блока. Никаких RPC внутри DB transaction.
- Initial operational budgets: poll 10 s; RPC deadline 10 s/request; block validation budget 60 s (с настраиваемым ограничением); connection/dial 5 s; max response 32 MiB после распаковки, max candidate/receipt count конфигурируется и тестируется; при превышении лимита отказ, не truncate. HTTP redirects отключены, TLS hostname verification обязательна, proxy policy явная. Respect Retry-After с bounded scheduling; retry full-jitter exponential 1–30 s, после длительного outage продолжать bounded polling, alert.
- DB lock_timeout 2 s, statement_timeout 5 s (для большого блока обосновать и настроить), bounded transaction deadline. Retry only classified transient errors (deadlock/serialization/connection uncertainty) с повторной проверкой state. Не повторять integrity violations. DB pool ограничен, context cancellation, no goroutine leaks. Shutdown: прекратить приём mutators, cancel scanner, дождаться rollback/commit, закрыть pool; неопределённый commit разрешается чтением на следующем старте.
- Head timestamp lag/clock skew: определить configurable bounds (например latest <= 2 min старости при нормальной сети и допустимый skew 30 s; finalized stale alert после 30 min). При outliers/degraded — не принимать новый order. Реальный threshold валидировать на тестовой сети; не использовать local time для финансового порядка.

## 4. Финансовая модель и формальные инварианты

### 4.1. Суммы и identity

1 ETH = 10^18 wei. Amount immutable, Go big.Int копируется на границе API. 0.01 = 10000000000000000; 0.02 = 20000000000000000; 0.03 = 30000000000000000. Никакого float64, int64 для wei, JS Number или numeric JSON. Строки canonical decimal без exponent, знака, пробелов, дроби и leading zeros (кроме "0" для баланса). Amount uint256 > 0; aggregated SUM unbounded NUMERIC с ресурсными лимитами и без overflow. UI форматирует decimal через BigInt/строковую арифметику.

SQL домен wei_positive: NUMERIC без coercive scale, NOT NULL на столбцах, CHECK integer/trunc, 1..2^256−1, исключение NaN/±Infinity. Не принимать 1.5 как 2 через NUMERIC(78,0). Hash bytea длины 32, address bytea длины 20; uint64 block height/tx index ограничить безопасным signed BIGINT диапазоном и отклонять overflow до SQL. UUID/crypto-random IDs для order/request; identity deposit = (chain_id, tx_hash), а не случайный UUID, не from+amount.

### 4.2. Double-entry

Технические счета:
- ASSET_SEPOLIA_ETH — дебетовая сторона признанного входящего актива;
- LIABILITY_CLIENT — кредитовая сторона клиента;
- LIABILITY_UNRECOGNIZED — кредитовая сторона нераспознанных поступлений.

Одна posting row = один debit account, один credit account, одна amount (получается по FK из immutable deposit; не дублировать значение). Никаких updates баланса в приложении. Credit balances SUM exact amounts по postings, debit balance внутренний. Не заявлять, что debit balance равен фактическому wallet balance: scope исключает другие движения и историю до anchor.

| После события | Debit asset | Credit client | Credit unrecognized |
|---|---:|---:|---:|
| Старт | 0 | 0 | 0 |
| R03 | 0.01 | 0.01 | 0 |
| R04 | 0.03 | 0.01 | 0.02 |
| Повтор R03/R04 | 0.03 | 0.01 | 0.02 |

### 4.3. Инварианты I01–I15

| ID | Формальное требование | Механизм |
|---|---|---|
| I01 | Не более одного deposit на (chain_id, tx_hash) | PK/unique |
| I02 | Не более одного deposit на (chain_id, block_number, tx_index) | Unique |
| I03 | Для каждого accepted deposit ровно один posting и наоборот | FK + PK + deferred completeness/atomic routine |
| I04 | Debit == credit по каждому posting; суммы > 0 | Одна amount, constrained accounts |
| I05 | asset = client + unrecognized = SUM(deposits.amount) | Exact reconciliation |
| I06 | Баланс ни одного visible account не уменьшается в рамках scope | Immutable positive postings |
| I07 | At most one active order | Partial unique index + lock |
| I08 | Closed order имеет один matched deposit; deposit не закрывает два orders | Unique FK, shape checks |
| I09 | Client posting iff deposit matched к одному closed order с exact amount, address, chain, h > activation height | Deferred cross-table check, routine, reconciliation |
| I10 | Unrecognized не имеет matched order, reason != MATCHED | Cross-table check |
| I11 | Между anchor и cursor все processed heights contiguous; parent hashes chained | Block records, lock, constraints, reconciliation |
| I12 | Каждый deposit привязан к уже сохранённому блоку той же сети/высоты/hash; block <= cursor | Composite FK, atomic transaction, reconciliation |
| I13 | Retry с тем же immutable input даёт тот же committed effect, conflicting input не silently ignored | Stable keys + payload comparison |
| I14 | Partial failure не виден в committed snapshot; cursor не регрессирует | Atomic transaction, lock, durable commit |
| I15 | Нельзя применять блок при HALTED или создавать новые postings через HTTP role | DB routine guard + grants |

DB invariants не доказывают, что внешний провайдер честен. Application correctness не означает стойкость к злонамеренному владельцу PostgreSQL.

## 5. Хранилище, DDL и транзакционные контракты

### 5.1. Логическая схема

Все таблицы в отдельной schema ledger; явные not null, FK, CHECK, уникальные constraints, timestamps timestamptz UTC. Не каскадировать удаление journal. Изменение schema только миграциями; checksum миграций. DDL ниже проектный контракт, не готовая проверенная миграция.

| Relation | Ключевые поля/ограничения |
|---|---|
| scanner_state | singleton PK=1, chain_id, genesis_hash, receiver, anchor_height/hash, cursor_height/hash, policy, halt_reason nullable, halted_at, updated_at; cursor>=anchor, identity immutable |
| processed_blocks | chain_id, number PK совместно, unique (chain_id, hash), parent_hash, hash, tx_root, receipt_root, tx_count, accepted_count, block_time, verified_at, verifier_version; anchor отдельный record/marker либо явно исключён |
| orders | id UUID PK, activation_request_id UNIQUE, chain_id/address, fixed amount, active/closed, activation_height/hash, created_at, closed_at, matched_chain_id/hash UNIQUE FK, CHECK state shape; partial UNIQUE constant/singleton where active |
| activation_requests | idempotency_key PK, payload_version/fingerprint, order_id UNIQUE, created_at; successful activation and request persisted atomically. Можно объединить с orders, если сохраняется контракт retry |
| deposits | PK (chain_id,tx_hash), block_number/hash/index, sender, recipient, amount_wei, receipt_status=1, observed_at; unique position; composite FK block identity |
| postings | PK/FK deposit key, debit_account fixed asset, credit_account in client/unrecognized, nullable matched_order_id UNIQUE FK, reason enum, created_at; CHECK account/reason/match shape |
| audit_events | id identity, event_type, entity IDs, correlation_id, block/order/request reference, outcome, reason_code, event_time, schema_version; no arbitrary secrets/raw payload |

Составной FK требует соответствующего UNIQUE на referenced columns; запрет неожиданных duplicate positions. Состояние order closed и posting match связываются двумя ссылками, валидируемыми на commit (deferrable FK/constraint trigger для touched keys). CHECK не использует SELECT в чужих таблицах. Перекрёстные ограничения реализовать маленькими deferred constraint triggers и ограниченными mutation routines; validate at commit, не выполнять полный SUM на каждую строку. Independent reconciliation — дополнительная защита, не замена transactional constraints. Использовать тесты прямого SQL под migration role для negative DDL cases.

Не хранить произвольный JSON как authoritative financial fact. Фиксировать версию verifier и provenance (source labels, agreed hash) без credential-bearing URL. Immutable fields запрещено изменять runtime; schema owner способен менять данные, что отражается в residual risk.

### 5.2. Роли и права

S06. Owner role NOLOGIN, отдельный migration/bootstrap credential; scanner_login, http_login, reconcile_readonly, backup_operator раздельны. Не выдавать superuser/CREATEDB/CREATEROLE/bypassrls runtime. REVOKE небезопасные grants у PUBLIC, включая EXECUTE на новых definer routines; запрет CREATE в используемых schema. Runtime users не owner объектов и не могут SET ROLE в owner.

- scanner_login: EXECUTE init/apply/latch routines; узкий SELECT cursor/identity. Нет прямых INSERT/UPDATE/DELETE/TRUNCATE таблиц, ALTER/DDL, activation.
- http_login: EXECUTE activate routine и SELECT ограниченных state/history views; нет scanner routines, mutable SQL, ledger data write.
- reconcile_readonly: SELECT необходимого journal/schema; no mutation.
- migrations: отдельный lifecycle; не доступны запущенному app; owner of definer routines with minimum rights.
- backup/restore: отдельная operator procedure, credentials вне frontend/runtime; restore в изолированное окружение, не в live DB.

SECURITY DEFINER routines только там, где необходимы; строго typed arguments, schema-qualified objects, фиксированный безопасный search_path (trusted schemas + pg_temp последним), no dynamic SQL, revoke PUBLIC EXECUTE в той же migration transaction. Не доверять клиентскому заявлению "verified": scanner credential может вызывать apply, поэтому DB проверяет бизнес-инварианты, но не заменяет проверку Ethereum. Скомпрометированный scanner остаётся trust boundary. Проверить реальные grants SQL-тестами с каждым login, включая невозможность смены роли и прямого изменения ledger.

### 5.3. ApplyBlock: единственный путь записи

S07. Псевдоконтракт (одна transaction, READ COMMITTED; все mutators соблюдают одинаковый lock order):

```text
BEGIN
  lock scanner_state row FOR UPDATE
  require !halted and identity fixed
  if block.height <= cursor:
      compare stored block identity AND complete accepted candidate set
      if exact: return ALREADY_APPLIED (no financial writes)
      else: integrity conflict
  require expected_cursor == state.cursor
  require block.height == cursor + 1 and parent == cursor.hash
  insert processed_block with agreed hash/roots/count
  for each candidate sorted by tx_index:
      validate amount/identity/position/receiver again
      insert immutable deposit
      choose current active eligible order (exact amount and h > activation)
      create posting with debit asset and credit chosen account
      if matched: close that order conditionally, verify one row updated
      insert business audit events
  verify per-block accepted count and relational completeness
  update cursor height/hash conditionally
COMMIT (durable)
```

Конфликт unique на новом height — integrity failure; нельзя общим ON CONFLICT DO NOTHING скрыть конфликт другого ключа. Для exact replay compare canonical persisted business payload и set of accepted candidates (hash/height/index/from/to/amount/status), block metadata и count, исключая operational timestamps; не переисполнять matching после появления нового order. Replay старого блока не регрессирует cursor. Если другой worker продвинул cursor в согласованную историю — reread state. Lock держать только на DB work, без RPC. Ошибка любого шага откатывает весь блок, включая empty block cursor advancement. При неопределённом COMMIT outcome перечитать из новой connection; если commit был — exact replay, иначе apply с тем же verified input и fresh cursor. No manual credit/debit/reset endpoint.

Durability: обычные logged tables, fsync/on, synchronous_commit/on для финансовой транзакции; не использовать UNLOGGED, небезопасный fsync off. Docker volume не backup; persistent restart проверяется отдельно. SQLSTATE классифицировать, не возвращать raw SQL errors пользователю.

### 5.4. Snapshot и независимая сверка

ReadState выполняется одной SQL statement либо read-only REPEATABLE READ transaction; order, balances, deposits, cursor принадлежат одному MVCC snapshot. Пагинация ordered (block_number, tx_index, hash), cursor opaque и ограничен; balances считаются по всему журналу, не странице истории. Health из процесса отделён от committed business snapshot и помечен своим observedAt.

S08. ledgerctl reconcile читает consistent snapshot и независимо проверяет I01–I15: anti-join missing/orphan postings, matched relations и reason rules, order amount/address/activation, блоки/continuity/count/cursor, точные суммы. Скан только read-only, не ремонтирует данные. Запуск на старте и периодически (начально каждые 60 s в небольшом стенде), а также make reconcile. Integrity mismatch → остановить mutation и latch, вывести reason code; no automatic fix. Дополнительный ledgerctl verify-chain: read-only повторный обход зафиксированного диапазона anchor+1..cursor с тем же quorum/root policy, сравнение accepted set; не передаёт заранее известные tx hashes scanner. Запуск перед сдачей, после restore и при инциденте. На большом объёме полный re-scan планировать отдельно, не обещать instant completion.

## 6. Поручение и matching

```text
NONE -> ACTIVE -> CLOSED
         ^          |
         |          +--> new explicit activation (new order ID)
         +-------------- (never reopen old order)
```

Состояния NONE/ACTIVE/CLOSED; на экране последнее поручение и active indicator. Нет cancel/edit/expire/manual match в MVP. Новый order после closed возможен только отдельным явным действием, новый idempotency key. Если нужен только один демонстрационный order, UI не активирует второй автоматически. Успешный order amount фиксирован на сервере.

S09. POST activation:
1. Строгий request, идемпотентный ключ клиента, проверить возможность активации. Если ключ уже committed и payload contract совпадает — вернуть тот же order даже если closed/halted; без нового RPC или mutation. Не использовать key как authentication.
2. Получить свежие latest heads от двух источников **вне DB transaction**. Не требовать равенства latest hash (реорганизации возможны); choose activation_height = max(latest heights), anchor hash соответствующего наблюдаемого head и источник. Если heads stale/unavailable или чрезмерно расходятся (начальный bound 8 blocks, настраиваемый) — 503, не создавать order.
3. В одной DB transaction lock scanner_state; повторно проверить key, halt, наличие active, identity, activation_height >= cursor, freshness anchor (bounded sample age, например 15 s). При stale sample/cursor race вернуть retryable error, обновить sample снаружи; не делать RPC под lock. При другом active order вернуть 409.
4. Persist order active + request key + audit в одном commit. Return created order только после committed readback. При timeout клиент сохраняет ключ и повторяет тот же request, не генерирует новый автоматически.
5. Пользователь отправляет перевод только после отображения ACTIVE.

Matching eligibility = active && receiver matches && chain matches && exact wei == expected && block_number > activation_height. Порядок block height, затем tx index; первый eligible закрывает, остальные unrecognized. Причины NO_ACTIVE_ORDER, BEFORE_ACTIVATION, AMOUNT_MISMATCH с детерминированным priority: если active отсутствует → NO_ACTIVE_ORDER; иначе если h<=activation → BEFORE_ACTIVATION; иначе сумма не равна → AMOUNT_MISMATCH; иначе MATCHED.

Activation height — граница политики, не точное время события. Окно между sample и commit и reorg latest могут привести к консервативному отказу от match или классификации платежа, добытого между sample/commit, как eligible. ТЗ допускает этот явно описанный риск при ручном учебном порядке; sender waits for ACTIVE. Нельзя заявлять абсолютную временную/клиентскую идентификацию. В production уникальный адрес/идентификатор на intent предпочтительнее. Решение не использовать время wall clock для matching.

## 7. HTTP/UI: контракт и безопасность

### 7.1. Публичный в пределах локального стенда API

| Method/path | Контракт |
|---|---|
| GET / | Embedded UI, no external scripts |
| GET /api/v1/state | Consistent snapshot, max page size 100, stable history cursor |
| POST /api/v1/orders | Только activate fixed order, Idempotency-Key UUID, JSON пустой объект |
| GET /healthz | Liveness, no DB credentials/details |
| GET /readyz | 200/503 readiness; DB, migrations, integrity, quorum status |
| GET /metrics | NEXT либо отдельный loopback operator endpoint; не нужен для сдачи |

Нет endpoints для hash input, credit, withdrawal, RPC proxy, alter recipient, set balance, reset/reorg. Unknown fields, duplicate JSON keys, trailing content, non-object/null, oversize, wrong method/type — отказ. Тело POST <= 1 KiB; Content-Type application/json; обязательные key и CSRF header; no arbitrary amounts. Unknown query params reject. Response errors fixed machine code + safe message + correlation ID; 400 malformed, 403 forbidden origin/token, 409 conflict, 413 too large, 415 unsupported media, 429 rate limited, 503 degraded, 500 sanitized unexpected. Exact retry created order returns stable identity (200 replay; first 201). Cache-Control no-store.

Пример **схемы состояния**, значения условны, не доказательство реального перевода:

```json
{
  "chainId": 11155111,
  "asset": "ETH",
  "recipient": "0x<20-byte-hex>",
  "order": {"id":"<uuid>","status":"ACTIVE","amountWei":"10000000000000000"},
  "balances":{"clientWei":"0","unrecognizedWei":"0"},
  "deposits":[],
  "nextCursor":null,
  "scanner":{"state":"READY","cursorHeight":"123","finalizedHeight":"123","observedAt":"<UTC>"}
}
```

Deposit содержит chainId, txHash, blockNumber (string), blockHash, txIndex, sender, recipient, amountWei, creditAccount, matchReason, orderID, blockTime, observedAt. Explorer URL строится только из проверенного hash и fixed Sepolia origin. Не добавлять API-вход для hash. No secret-bearing fields.

### 7.2. UI

Один экран: тестовая сеть и copy address, activation button (disable при active/degraded), статус order, два exact balances, table/list detected deposits с reason и explorer links, scanner cursor/finalized/lag, timestamp и статус integrity. Poll /state примерно каждые 3 s, no overlapping fetch, ограниченный retry. Не показывать fake success, пока не committed. При недоступности последнего snapshot отображать stale banner; не обнулять balances. Pending state только интерфейсный статус ожидания, не неподтверждённое начисление. Responsive и keyboard accessible. Адрес не подменяется пользовательским параметром.

S10. Локальный стенд: publish host port только 127.0.0.1 (внутри container bind 0.0.0.0 допустим только при такой публикации и отсутствии внешнего маршрута); DB ports не publish. Strict Host allowlist с expected host:port, exact Origin для unsafe methods, Fetch Metadata/CrossOriginProtection плюс same-origin CSRF token из криптослучайного local UI session/instance; не логировать token. No wildcard CORS, reject unknown origins/host incl DNS rebinding, no state changes via GET. Локальный token защищает browser boundary, не является аутентификацией других локальных процессов. Удалённая публикация запрещена без отдельного IAM/TLS проекта. Header/cookie behavior тестировать реальным браузером и HTTP clients; не полагаться только на CORS.

S11. XSS/HTTP: html/template contextual escaping, DOM textContent, no innerHTML/eval, no inline JS/CDN; CSP default-src 'self', script-src 'self', style-src 'self', object-src 'none', base-uri 'none', frame-ancestors 'none', form-action 'self'; X-Content-Type-Options nosniff, Referrer-Policy no-referrer, fixed explorer origin with rel noopener noreferrer. Security headers на error responses. Timeouts ReadHeader/Read/Write/Idle, MaxHeaderBytes, body limit, bounded request rate/concurrency (начально activation 5/min, state 30/min burst; validate UI polling). Request context and safe recovery; no debug/pprof public. Если reverse proxy когда-либо появится, forwarded headers доверять только известному proxy.

## 8. Безопасность разработки и эксплуатации

### 8.1. Модель угроз (STRIDE + финансовые риски)

| ID | Угроза / актив | Обязательный контроль | Остаточный риск |
|---|---|---|---|
| S01–S03 | Wrong network, fake/reorg history, fork gap | Fixed chain/genesis/address, dual finalized headers, continuity | Collusion/common provider infrastructure, catastrophic consensus |
| S04–S05 | Missing/altered tx or receipt, wrong status/recipient, self transfer | Commitment checks, strict decoding, recovered sender, scope | Internal transfer/net balance outside scope |
| S06–S07 | Unauthorized mutation, replay, race, partial commit | Separate DB roles, constrained routines, lock, unique+FK, immutable journal | Compromised scanner or DB admin |
| S08 | Silent data corruption / financial imbalance | Independent reconciliation, verify-chain, durable halt | DBA can alter DB and logs; not tamper-proof |
| S09 | Order confusion, retries, old payment closing new order | Stable idempotency, exact matching, height anchor, one active | Public amount match not identity, sample/commit window |
| S10–S11 | CSRF, XSS, DNS rebinding, unsafe API | Strict host/origin, local-only, token, escaping, bounded HTTP | Malicious local OS/user |
| S12 | SSRF, credential leakage, compromised transport | HTTPS fixed endpoints, no request URLs, no redirects, sanitized log | Compromised trusted endpoints/host |
| S13 | SQL injection / privilege escalation | Typed parameterized SQL, safe definer routines, least privileges | Migration/owner compromise |
| S14 | Resource exhaustion / provider rate limit | Bounds, cancellation, backoff, metrics and degraded mode | Public provider can deny service |
| S15 | Supply chain / vulnerable dependency | Pins, SBOM, scans, review, reproducible build metadata | Zero-days, upstream compromise |
| S16 | Data loss / restart / backup misuse | durable DB, tested backup/restore, no auto rewind | Single-node hardware loss, no HA |
| S17 | Repudiation / secret logs / audit gap | Atomic audit, structured sanitized logs, operator evidence | Local admin can modify storage |
| S18 | Wallet secrets accidentally enter service | No key fields/sign/send methods, secret scan, external wallet | Compromise of external test wallet |

All S controls are verified before release; severity based on integrity, availability and credential exposure. Threat model records actor, entry point, asset, control, test ID, residual risk and owner. No real funds, third-party accounts or live offensive testing. Threat tests use owned isolated fixture/DB services.

### 8.2. Secret/config and network policy

S12/S18. Config allowlist for two HTTPS providers, no URL from HTTP requests or tx data. Validate scheme/host/port/path, disallow userinfo/fragment and unexpected redirect; default public HTTPS, no skip TLS verification. Prevent accidental access to loopback/private/metadata endpoints in real mode; if custom proxy/private dev RPC needed, explicit test-only config and egress policy. DNS and network boundaries are defense-in-depth, not full proof against DNS manipulation. Secret RPC tokens in local secret files/env, not command line, repository, prompts, UI, logs or Docker image. Redact entire credential-bearing URLs, headers, DSN, query/path params; logs contain provider alias and normalized error code. JSON-RPC response size limit applies before unbounded parsing including decompression. No raw payload logging. No private keys even in service env. Tests use synthetic secrets and assert logs/evidence not containing them. .env.example dummy values only; local .env/secret files ignored, restrictive permissions.

S13. Parameter binding pgx, no string interpolation into SQL including ORDER BY (fixed enum clauses), validate all IDs/sizes. DB server available only on private Compose network; remote DB requires verified TLS, not sslmode=disable outside isolated local test. Migration role isolated from app. Separate credentials at startup; secrets through Docker Compose read-only mounts or explicit local mechanism, not baked in Dockerfile.

### 8.3. Containers and supply chain

S15. Multi-stage build, nonroot app UID, minimal runtime image with CA certificates, read-only root filesystem, tmpfs where needed, drop all unnecessary capabilities, no-new-privileges, no host network/privileged mode/Docker socket, bounded CPU/memory/pids, healthchecks, graceful shutdown, explicit volume. PostgreSQL data directory writable only for DB, not app. DB root/superuser used only bootstrap. Build with locked toolchain and modules; go mod verify, pinned image digests and CI actions; SBOM and dependency license inventory; verify provenance/release artifact signatures when upstream supplies them. Do not copy GPL/AGPL or source-available code into project without reviewing license and obligations. Reference ideas only.

Gate: govulncheck reachable vulnerabilities and image/dependency scan findings reviewed; no unresolved Critical/High affecting deployed components, no leaked secrets, no untriaged security scanner results. Any lower finding has written rationale, scope, owner and follow-up. Don't silently suppress gosec/staticcheck; false-positive exception narrow and documented. CI permissions least privilege, no real RPC/DB/wallet secrets in PR jobs, dependency update separate PR/review, protected branch/signing where actual host supports. Build evidence includes commit/tree digest, toolchain, module list and image digests. No claim of byte-identical reproducible build until independently measured.

S17. Use structured slog; stable event codes. Business audit (order activation/closure, accepted deposit/posting, block commit) atomically persisted with business transaction; failure outside DB logged separately with correlation. Audit records include actor category (local operator/scanner), operation ID, chain, order/hash/block, old/new state, reason, timestamp, outcome. No authentication secret or private keys; sanitize untrusted strings, bounded message lengths, no raw request dumps. Audit/DB tables append-only for runtime, read-only operator export; retention for demo documented. Admin log tampering not covered; production requires separated centralized/tamper-evident logging and access governance.

### 8.4. Operational readiness and recovery

S14/S16. Health: liveness means process responds; readiness means schema/DB/identity/quorum and no halt, define CATCHING_UP separately. Metrics/structured status: last successful block/time, cursor, agreed finalized/latest, lag blocks/time, RPC latency/errors/429/retry count, block/receipt verification failure, duplicates, accepted deposits/credits/reasons, DB commit retries/lock waits, reconciliation result. Avoid tx hash/secret as metric labels. Initial targets on fixture environment: no lost/duplicated accepted deposits under 100 replay/concurrency attempts; bounded memory, request timeout, clean shutdown; measure block processing and catch-up, not promise throughput or chain latency. Alert conditions: integrity failure immediate; sustained RPC/DB errors, finalized stale > threshold, growing lag, reconciliation failure, disk full. Incident runbook: halt writes -> preserve evidence -> compare identity/roots/cursor/journal -> isolate source -> read-only verification -> explicit operator recovery outside normal API. Never delete journal to make balances agree.

Backup: pg_dump custom-format using backup credential, preserve metadata/roles/migrations separately, access-restricted backup with checksum. Restore to fresh isolated database and run migrations/grants verification + reconciliation + chain cursor verification; restart from restored cursor with no double credit. For demo RPO of committed state under normal restart = 0 subject to DB durability; catastrophic volume loss RPO depends on last backup, no invented RTO/RPO guarantees. Test stop app/container and DB restart; avoid destructive volume removal on real demonstration. A backup is not validated until restore exercise passes.

## 9. Дополнительные первоисточники и использование open source

| Источник | Заимствуемый принцип / ограничение |
|---|---|
| [Ethereum JSON-RPC](https://ethereum.org/developers/docs/apis/json-rpc/), [Execution APIs](https://ethereum.github.io/execution-apis/), [Gasper](https://ethereum.org/developers/docs/consensus-mechanisms/pos/gasper/) | Standard block tags/receipt/finality; RPC isn't consensus proof |
| [go-ethereum](https://github.com/ethereum/go-ethereum), [ethclient](https://pkg.go.dev/github.com/ethereum/go-ethereum/ethclient), [core/types](https://pkg.go.dev/github.com/ethereum/go-ethereum/core/types), [hashing.go](https://github.com/ethereum/go-ethereum/blob/master/core/types/hashing.go), [receipt.go](https://github.com/ethereum/go-ethereum/blob/master/core/types/receipt.go) | Typed blocks, receipts, header hashes, trie commitments; use audited ecosystem implementation, not claim formal audit of selected version |
| [EIP-7702](https://eips.ethereum.org/EIPS/eip-7702), [EIP-55](https://eips.ethereum.org/EIPS/eip-55) | Passive address caveat and address validation |
| [Postgres locking](https://www.postgresql.org/docs/18/explicit-locking.html), [isolation](https://www.postgresql.org/docs/18/transaction-iso.html), [numeric](https://www.postgresql.org/docs/18/datatype-numeric.html), [constraints](https://www.postgresql.org/docs/18/ddl-constraints.html), [CREATE FUNCTION](https://www.postgresql.org/docs/18/sql-createfunction.html), [pg_dump](https://www.postgresql.org/docs/18/app-pgdump.html) | Transaction boundary, exact types, safe definer, consistent backup |
| [TigerBeetle safety](https://docs.tigerbeetle.com/concepts/safety/), [reliable transaction submission](https://docs.tigerbeetle.com/coding/reliable-transaction-submission/), [data modeling](https://docs.tigerbeetle.com/coding/data-modeling/) | End-to-end idempotency, immutable transfers, double entry |
| [ADAMANT ETH storage](https://github.com/Adamant-im/ETH-transactions-storage), [Trezor Blockbook](https://github.com/trezor/blockbook), [Blockscout](https://github.com/blockscout/blockscout), [Ethereum ETL](https://github.com/blockchain-etl/ethereum-etl) | Scanner/backfill concepts only; not direct financial-core reuse |
| [Formance](https://github.com/formancehq/ledger), [Blnk](https://github.com/blnkfinance/blnk) | Financial core design references, not extra services |
| [OWASP ASVS 5.0](https://asvs.owasp.org/), [SSRF](https://cheatsheetseries.owasp.org/cheatsheets/Server_Side_Request_Forgery_Prevention_Cheat_Sheet.html), [CSRF](https://cheatsheetseries.owasp.org/cheatsheets/Cross-Site_Request_Forgery_Prevention_Cheat_Sheet.html), [Logging](https://cheatsheetseries.owasp.org/cheatsheets/Logging_Cheat_Sheet.html) | Map applicable web security requirements to tests; not claim full ASVS compliance |
| [NIST SSDF 1.1](https://csrc.nist.gov/Pubs/sp/800/218/Final), [Go Security Best Practices](https://go.dev/doc/security/best-practices), [govulncheck](https://go.dev/doc/security/vuln/), [Go net/http](https://pkg.go.dev/net/http#CrossOriginProtection) | Secure SDLC, fuzz/race/vuln, cross-origin controls |
| [Docker secrets](https://docs.docker.com/compose/how-tos/use-secrets/), [Testcontainers Go](https://github.com/testcontainers/testcontainers-go), [Gitleaks](https://github.com/gitleaks/gitleaks), [Trivy](https://github.com/aquasecurity/trivy), [Foundry](https://github.com/foundry-rs/foundry) | Isolated test env, secrets, supply-chain checks, optional Anvil |

Additional research for v1.0 included official Ethereum RPC/ethclient, go-ethereum trie/receipt contracts, PostgreSQL consistency and numeric semantics, TigerBeetle safety/retry, Go HTTP protections, OWASP, SSDF and Docker secrets. RESEARCH.md contains broader comparisons and the ADAMANT source-level observation. These references substantiate design practices, not a complete audit of every source repository. Check exact versions/commits, licensing and API signatures at implementation. Do not advertise compliance with 757-P, FZ, FSTEC/FSB or an assurance level based on this stand alone.

## 10. Пошаговая реализация и gates

Работа начинается после согласования настоящего проектного решения. На каждом этапе: inspect -> implement -> review diff -> focused checks -> record actual result -> gate. Test evidence хранить как sanitized commands/results; не писать "PASS" до выполнения. В CI отдельные deterministic jobs; реальные Sepolia переводы отдельный manual acceptance, не зависят от CI. P0/P1 ниже не означают, что P1 можно игнорировать при заявлении полного v1.0.

### G00 — Foundation / requirements lock

**Результат:** ADR-001..010, threat model, exact acceptance matrix, project-local Go module, pinned Go/modules/tools, Makefile, baseline CI, .gitignore and secret policy. Проверить рабочий tree, не трогать другие проекты. Проверить Go/Docker daemon/ARM64 image, official versions/advisories, public RPC capability including both chain identities and block receipts. Уточнить verified go-ethereum API for current fork, raw JSON validation, trie root; маленький read-only spike на свежем finalized block с локальным вычислением roots. Ни одного wallet secret.
**Gate:** reproducible tool setup; build/test empty skeleton; recorded dependency/ABI results; root computation matches live header from both endpoints or explicit blocker resolved; no changes outside scope. Если RPC limits или incompatibility — исправить design/ADR, не silently downgrade.

### G01 — Domain and exact money

**Результат:** address/hash/wei value types, defensive copies, exact formatting, validated config, error taxonomy, pure reference matching model for testing. Tests boundary integers, invalid hex, mixed case, zero, uint256 max, max+1, 0.01/0.02 conversions, JSON strings, no float, aliasing/race.
**Gate:** unit/fuzz/race pass; invalid network, receiver and amounts rejected; no config secrets in logs; T01/T02/T03.

### G02 — DB schema and privilege model

**Результат:** migrations, singleton state, ledger tables, safe definer routines skeleton, roles and grants, constraints. Migration from clean DB, second run idempotent/no uncontrolled schema changes, transactional failure test, schema/grants verification, DB durability settings. Real Postgres integration in isolated DB.
**Gate:** direct SQL negative tests reject fractional/NaN/out-of-range/NULL/duplicate rows, bad FK/state/account/role; runtime cannot mutate tables or other routines; no app owner credentials; T04–T06. No migration reset of existing demo data.

### G03 — Ledger atomicity and matching

**Результат:** ApplyBlock, ActivateOrder, immutable postings, audit, idempotency, consistent snapshots, reference-model comparison. Implement full transaction error handling and SQL constraints. Test exact duplicates/conflicting payloads, two workers, multiple eligible tx, activation race, lost response/commit, wrong order, empty block.
**Gate:** R02–R05 with fixtures; I01–I15 checked after every successful/failed operation; 100 replay/concurrency attempts; fault injection at each mutation step and before commit; no duplicate closure or half commit; T07–T15. Testing lost ACK via controlled proxy/connection interruption or explicit commit-success-then-error harness; document which case truly exercised.

### G04 — RPC adapter and cryptographic data verification

**Результат:** read-only HTTPS clients, bounded transport and strict decode, dual chain/genesis/header checks, root verification, signer/address filters, receipt candidate blocks, fork-safe handling. No arbitrary RPC forwarding. Verified fixtures generated with official primitives; malformed/tampered examples independent negative cases.
**Gate:** T16–T22 pass: live read-only header/tx/receipt roots verified with pinned library, missing/wrong status rejected, failed/wrong recipient ignored, false chain and missing tx detected, receiver policy and resource limits tested. Record actual observed requests, not transfer claims.

### G05 — Scanner, finality and recovery

**Результат:** state machine, anchor/init, durable checkpoint, quorum polling, bounded retries, no unsafe fallback, halt latch and shutdown. Simulated chains with deterministic sequence, empty blocks, multiple candidates, stale heads, disagreement, provider outage, missing blocks, DB crash.
**Gate:** exact cursor advancement and recovery, no credit when one RPC unavailable or hash disagrees, correct prefix replay, persistence across app/DB restart; T23–T27. Reconcile startup pass, no silent gap or reset.

### G06 — HTTP API and UI

**Результат:** one screen and typed API, activation with idempotency, same-origin token/Host/Origin checks, pagination and exact formatting, security headers, timeout/limits. Real browser checks at desktop/mobile sizes, with fixture chain, actual PostgreSQL.
**Gate:** T28–T32 pass; no tx-hash input, no arbitrary amount/receiver/credit API, duplicate POST safe, coherent snapshot, failed/closed states visible, CSRF/Host/XSS checks and UI functional smoke. Visual styling secondary to correctness.

### G07 — Reconciliation, observability and fault resilience

**Результат:** read-only reconcile/verify-chain CLI, audit events, safe logs, health and runbook, backup/restore commands. Test deliberate inconsistency in isolated privileged fixture DB (not real demo); exact integrity halt.
**Gate:** T33–T36 pass: restore into fresh DB and reconcile; restart and backfill without double credit; DB outage/disk/lock error simulated where feasible, no secret logs, integrity state persists, alert evidence. Record which failures simulated vs actual.

### G08 — Secure delivery / system checks

**Результат:** minimal nonroot container, Compose, pinned dependency/CI, test automation, vulnerability and secret checks, SBOM, license report, review. Cold start from clean environment (fresh DB) with one command, no privileged runtime, health readiness.
**Gate:** make check success, build and container smoke, network/published ports checked, all findings triaged, no unresolved high/critical applicable vulnerability or secret, no race/invariant failure, no hidden skips. T37–T39. Independent code review of auth boundary, DB transaction, roots, exact amount and failure paths; verify diff and test coverage mapping.

### G09 — Real Sepolia demo and delivery

**Результат:** clean persistent demo DB, own fresh sender and receiver in external test wallet, funds >=0.03 Sepolia ETH + gas (faucet; verify balance before sending); no private keys in service. Start scanner before any receiver transfer. Activate, send 0.01, wait agreed finalized detection, capture exact state; only then send 0.02 without activation, wait detection, capture second state; restart and reconcile.
**Gate:** R03/R04/R07/R10 with real tx hashes observed after commit, explorer/receipt/block evidence, final balances 0.01/0.02, exactly two postings and one closed order in isolated clean scenario; duplicate re-read test and restart unchanged; read-only verify-chain independently confirms accepted set; T40–T42. If faucet unavailable or finality stalled, report incomplete real gate, do not simulate evidence. No arbitrary time promise.

## 11. Test matrix (обязательная трассировка)

Все тесты deterministic except explicitly real network; fixed clock/seed where applicable, no live external account mutation in automated suite. Each test record: ID, command, expected, actual, status, fixture/evidence, relevant commit. DB integration includes true DB transactions, not mocked repository. Test design uses valid Ethereum roots for positive fixtures and intentionally invalid roots/metadata for negatives.

| ID | Сценарий | Критерий | Gate |
|---|---|---|---|
| T01 | Wei exact 0.01/0.02, max, max+1, zero, invalid encodings, fuzz | I04/I05, no float/panic | G01 |
| T02 | Address/hash strict length/checksum; wrong network/zero/config | S01 | G01 |
| T03 | Big.Int aliasing, decimal UI formatting, JSON string | exact, no mutable alias/race | G01 |
| T04 | clean migration, rerun, failure rollback, schema version | correct schema/constraints | G02 |
| T05 | malformed numeric/NaN/Inf/NULL, duplicate PK, wrong FK/state, missing posting | reject, I01–I12 | G02 |
| T06 | role attempts direct DML/DDL/other routines/SET ROLE | deny, S06/S13 | G02 |
| T07 | activate, accepted 0.01 then 0.02 | R03/R04, exact expected balances | G03 |
| T08 | duplicate block/deposit/order request, after new order | exact replay, no new posting | G03 |
| T09 | conflicting hash payload or same position other hash | rollback/integrity halt | G03 |
| T10 | wrong amount, no active, before activation | deterministic unrecognized reason | G03 |
| T11 | two eligible deposits same block; order by index | first closes, second unrecognized | G03 |
| T12 | 100 duplicate/concurrent worker attempts + concurrent activation | I01–I15, one active/closure | G03 |
| T13 | failure after every DB step (block/deposit/posting/closure/audit/cursor), before commit | no partial effect, successful retry | G03 |
| T14 | COMMIT ACK loss, activation response lost then retry after closure | readback/replay stable ID, no extra order | G03 |
| T15 | consistent snapshot under parallel writes, empty block | I05/I11/I14 | G03 |
| T16 | dual identity and header hash consistency, wrong chain/genesis | reject wrong network | G04 |
| T17 | valid full block, missing/reordered/altered tx, empty block root | verify tx root or reject | G04 |
| T18 | receipt status 0/1/missing/null/invalid; count/index/hash/type mismatch | status 0 skip, malformed no commit | G04 |
| T19 | tampered receipt status same header; valid root wrong metadata | root/metadata failure | G04 |
| T20 | wrong to, contract creation, zero, self, passive receiver code/authority violation | no credit or explicit halt | G04 |
| T21 | 429, slow response, oversized/decompression, redirect, TLS fail | bounded retry/fail closed | G04 |
| T22 | current real finalized block locally recomputed tx and receipt roots | agree header, read-only actual evidence | G04 |
| T23 | latest/safe ahead, one provider down or lagging | only agreed finalized, no fallback | G05 |
| T24 | discontinuity/confirmed finalized disagreement | halt, no credit/cursor skip | G05 |
| T25 | missing block/receipt, transient DB/HTTP error, restart/backfill | resume same block, no loss | G05 |
| T26 | two workers, stale expected cursor; persisted halt on restart | no regression; halt remains | G05 |
| T27 | shutdown during scan/commit, restart changed config, initial anchor once | durable identity/checkpoint | G05 |
| T28 | strict HTTP methods/body/JSON/keys/content-type, unsupported inputs | sanitized status, no hash/manual credit | G06 |
| T29 | wrong Host/Origin/token, form POST, CORS, local browser | deny cross-origin, allowed same-origin | G06 |
| T30 | activation retries / stale anchor / concurrent different key | stable ID or controlled conflict | G06 |
| T31 | rendered XSS payload, CSP/no-store, explorer URL validation | no script execution/open redirect | G06 |
| T32 | browser fixture E2E, exact balances, pagination, stale health, mobile | R08, coherent view | G06 |
| T33 | privileged injected inconsistency in isolated DB | reconcile detects; halt, no auto fix | G07 |
| T34 | backup restore fresh DB, grants, restart from cursor | exact state and no duplicate | G07 |
| T35 | secret-bearing RPC/DSN/error fixtures, audit atomicity | no leak, complete safe audit | G07 |
| T36 | operational error/lag, bounded resources, read-only verify | visible degraded/halt, no mutation | G07 |
| T37 | build/container/Compose smoke, runtime nonroot/grants/no exposed DB | S06/S15 | G08 |
| T38 | go vet/race/fuzz/staticcheck/gosec/govulncheck/gitleaks/Trivy/SBOM | gates in §8.3 | G08 |
| T39 | independent diff/review/acceptance traceability | all R/S/I covered, no unresolved critical defects | G08 |
| T40 | real activation + 0.01 ETH | closed, client=1e16, unrecognized=0 | G09 |
| T41 | real 0.02 ETH without activation | client=1e16, unrecognized=2e16 | G09 |
| T42 | restart real demo, independent read-only chain reconciliation, explorer | exact preserved state and provenance | G09 |

Add tests whenever a defect is found; pin regression case before fix when feasible. No reliance on coverage percentage alone. Optional additional tests: Anvil revert receipt, property-based randomized order/block sequence comparing reference model, long soak and benchmarks; do not claim these performed until actual evidence.

## 12. Команды, CI и артефакты сдачи

Expected interface after implementation:
```sh
make run       # prerequisites in README; compose build/up with migration
make check     # deterministic full automated tests + security checks
make reconcile # read-only DB verification
make verify-chain # read-only independent scan through committed cursor
make backup    # operator backup, no secret output
make restore-test # restore into isolated test DB, verify
make down      # stop only; preserve volumes
```

No default reset target deleting demo volumes. make check uses own isolated DB/environment and synthetic RPC; no real wallet or RPC credential required for deterministic tests; vulnerability DB/image scan may require network or explicitly pinned DB snapshots. Include gofmt verification, go mod verify, go test ./..., go test -race ./..., go vet ./..., bounded fuzz suite with selected targets, integration/E2E, static/security scans. Pin tool versions and document requirements. Fail nonzero on required failures; do not use blanket || true. Live read-only smoke is separate command (make rpc-smoke) and manual real funds demo separate from deterministic automated acceptance. CI: clean build/test, integration, SAST/SCA/secrets/container/SBOM, evidence; no PR job with real secrets. Security check unavailability = gate not completed.

### 12.1. Реальная демонстрация — порядок

1. New sender/receiver in own external test wallet. Confirm Ethereum Sepolia 11155111; no mainnet. Use official [faucet list](https://ethereum.org/developers/docs/networks/#sepolia), current availability/requirements must be checked before obtaining funds. Need 0.03 test ETH + actual gas; no fixed gas estimate promised. No seed/key sharing.
2. Configure receiver and both endpoints; initialize clean ledger at agreed finalized anchor, confirm no receiver transfers prior to intended scenario. Run one command, verify READY + zero balances.
3. Activate fixed 0.01 order via UI; confirm committed ACTIVE. Send exactly 0.01 from external wallet. Do not provide its hash to service. Wait finalized scanner and verify closed/order/posting/source; record public tx/block info from service.
4. Without new order send exactly 0.02. Wait verified credit. Check exact balances, reasons, two deposit/posting records, one closed order.
5. Restart app/DB without dropping volume. Reconcile and independently verify chain range. Test duplicate processing via automated replay harness (not public API reset). Capture final state and actual commands.
6. If unrelated third-party deposit arrives at publicly visible receiver, do not delete; report observed fact, choose fresh clean test setup explicitly for required reproducible scenario if needed. No manufactured history.

### 12.2. Что положить в evidence/

- build/test-run: timestamp UTC, commit/tree digest, tool versions, full relevant commands, counts of pass/fail/skip and sanitized diagnostics; integration and real container proof.
- security-summary: findings and disposition, SBOM/versions, role/grants evidence, secret scan results, actual threat control coverage.
- sepolia-run.md: date, public address, chain ID, initial anchor, activation height/hash, both detected tx hashes/block numbers/hashes/receipt status, agreed finalized headers, explorer URLs, before/after API snapshot and screenshot, restart/reconciliation. No screenshots of private keys, no raw tokens.
- restore-run: backup checksum, isolated restore, reconciliation, observed restart behavior.
- README: concise setup, one command launch and one automatic check, real faucet/transfer steps, architecture/alternative decisions, limits. AI usage: real division of work, one concrete accepted/corrected/rejected AI suggestion and how verified, agent roles only if actually used; no fictitious tests or agent claims.

## 13. Definition of Done

Release accepted only if:
- R01–R12, S01–S18, I01–I15 mapped to real code/test evidence; G00–G09 terminal PASS or a user-approved explicit scope change. No unresolved integrity/security failure.
- Correct amounts 0.01 client + 0.02 unrecognized observed through real Sepolia; duplicates, failed/wrong-address negative tests, restart and reconciliation verified.
- Exact atomic commit, constraints and roles tested on real PostgreSQL. Root verification tested locally on tampered fixtures and real read-only block. No fallback to latest, no wallet secrets, no manual credit.
- Cold start and make check reproducible; README and short actual AI report delivered; all modified files inside task-3. Review git diff --check and new/untracked files explicitly, not just tracked diff. No unrelated repository changes.
- Every unexecuted check or failed external dependency explicitly marked, including inability to obtain faucet funds or provider availability. No simulated "real" hashes, tests or compliance.

## 14. Production roadmap (NEXT, deliberately not in MVP)

A real depositary requires separate trust and regulatory design: independent EL/CL nodes/light-client verification, HA database and tested PITR/DR, cryptographically attributable audit exported to isolated storage, authenticated operators and RBAC/segregation of duties, per-intent address mapping, risk/compliance policies, full asset movement model including internal transfers and reorg correction by compensating postings, wallet/key custody/MPC/HSM, multi-asset accounting, monitoring and incident management. It may add transactional outbox with idempotent consumers, load/chaos tests, formal specs/model checking, hardware/host isolation and third-party security assessment. Do not insert this scope into the educational stand or call it compliant merely because we use selected production patterns.

**Final decision:** quality comes from strict trust boundaries, deterministic input verification, exact financial invariants, atomic state transition, least privilege and reproducible evidence, not from the number of microservices. This spec is ready as an implementation baseline; no application, test suite, local root recomputation, backup restore or real deposit run has been implemented/executed in this documentation turn.


## 15. Custody integration baseline (v1.1, 26.12.2026; TARGET)

В дополнение к разделу 14, [CUSTODY_ARCHITECTURE.md](../CUSTODY_ARCHITECTURE.md) фиксирует production-oriented границы, а [CUSTODY_RESEARCH.md](../CUSTODY_RESEARCH.md) — обоснования и нормативные условия. Существующие R/S/I, G00–G09, запреты sign/send, test-only keys и inbound-only acceptance остаются неизменными. Нельзя заявлять успешную реализацию по наличию исходников или этой спецификации.

| ID | Дополнительный целевой контракт (отдельный integration gate C5) |
| --- | --- |
| LED-C01 | Стабильные chain_id/asset/wallet_id/tenant/client identifiers и наблюдаемая chain identity; не считать адрес клиентской идентичностью. Контракт event provenance/version. |
| LED-C02 | Exact double-entry ledger, separate available/reserved/posting balances; атомарный hold + unique intent/reservation ID, reject insufficient funds; immutable postings. |
| LED-C03 | Settlement only after agreed canonical observation; separate success, failed receipt/gas, replacement/unknown outcomes. Same idempotency key with differing payload -> integrity conflict. |
| LED-C04 | At-least-once events with atomic outbox/inbox at boundaries, no network calls inside ledger transaction, replay/restart without duplicate effects. |
| LED-C05 | Continuous independent reconciliation of controlled addresses/assets, pending movements and liabilities, mismatch alarm/freeze; no silent adjustment. Reorg compensation instead of deletion in production profile. |
| LED-C06 | Role-scoped read/activation plus future integration API mTLS and tenant scoping; ledger never holds MPC shares or constructs/broadcasts signed transactions. |
| LED-C07 | Restore, lost ACK, concurrency, stale state, provider disagreement, exact conservation and audit tests with real PostgreSQL. |

Реализация LED-C02/03 outgoing semantics относится к отдельному будущему integration profile (не выводить средства из текущего стенда). Для самостоятельной сдачи приоритет — реальные два поступления, независимая верификация, атомарность и восстановление. В production отдельная модель учёта и правовое согласование для цифровых счетов, gas, внутренних переводов, отчётности и хранения данных. Статус LED-C01–07: TARGET, без нового доказательства выполнения.
