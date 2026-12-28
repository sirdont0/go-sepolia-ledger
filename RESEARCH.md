# Sepolia Ledger — исследование архитектуры и безопасности

**Дата:** 17 декабря 2026 г.  
**Область:** исключительно вариант 3 из `../Тестовое задание.md`; исходная `SPEC.md` сохранена.  
**Статус:** проектное решение, не реализованный сервис. Проведены чтение исходного задания, анализ публичных первоисточников и read-only проверка двух RPC. Реальные учебные переводы, сборка приложения и тесты БД ещё не выполнялись.

## 1. Резюме и границы

Это небольшой **deposit processor**, а не криптокошелёк: он обнаруживает факт поступления из внешней сети, проверяет его и отражает в финансовой системе. Центральный риск — не потеря приватного ключа (ключей в сервисе вообще нет), а неверное, повторное или пропущенное зачисление. Основная архитектура: один Go-процесс, HTTP JSON-RPC Sepolia, последовательный finalized scanner, PostgreSQL, внутренний двухсторонний журнал, простой локальный HTML/JS UI. Go-ethereum и pgx — библиотечные зависимости, а не готовый внешний сервис обработки денег. Индексаторы и промышленные ledger используются как референсы.

| Требование оригинала | Решение | Доказательство при сдаче |
|---|---|---|
| Перевод 0.01 ETH после активации | Автоматический scanner и matching | Реальная транзакция, закрытое поручение, клиентский баланс 0.01 |
| Перевод 0.02 без нового поручения | Не найдено активное поручение → unrecognized | Второй реальный перевод, баланс клиента не меняется |
| Повторное чтение | Персистентные уникальные идентификаторы + атомарный commit | Интеграционный тест повтора и рестарта |
| Неуспешная/чужая транзакция | Проверка адреса, статуса, привязки receipt | RPC fixtures + проверка БД |
| Хэш только после обнаружения | Никакого ввода hash, импортируемых deposits или manual credit API | Контракт API, наблюдение UI |
| Один экран | Адрес, одна активная заявка, два баланса, список поступлений | Реальная демонстрация |
| Воспроизводимость | `make run`, `make check`, README, evidence | Стенд на чистом окружении |

Ограничения: одна сеть 11155111, один актив, один выделенный обычный EOA без делегированного кода, прямые входящие top-level ETH transfers с положительным value. Не учитываются internal transfers, токены, contract creation, вывод средств, газ, mainnet, reorg rollback, промышленный индексатор, KYC, интеграции с вариантами 1/2. Два пользовательских счёта остаются единственными видимыми. Указанные ограничения следует явно повторить в README; это не полный промышленный custody/ledger.

## 2. Сравнение способов обнаружения

| Метод | Плюсы | Ограничения | Решение |
|---|---|---|---|
| `eth_getBlockByNumber(height,true)` | Стандартный RPC, точный порядок, самостоятельное обнаружение, backfill | Читаем все tx блока; требуется receipt | **Выбрать** |
| `eth_subscribe(newHeads)` | Быстрая реакция на голову | Разрыв подписки, новые heads могут относиться к reorg; нужен polling/backfill | Не требуется в MVP |
| `eth_getLogs` | Эффективно для контрактных событий | Обычный ETH перевод может не иметь логов | Не подходит |
| `eth_getBalance` | Дешёвое наблюдение баланса | Не отличает операции, не даёт хэш, игнорирует порядок, не заменяет журнал | Только диагностика |
| Explorer/indexer API | Готовая история адреса | Дополнительное доверие, лимиты, не независимый RPC scanner | Explorer только для ссылки и ручной сверки |
| `debug_trace*` | Внутренние движения ETH | Не стандартный обязательный RPC, дорого, расширяет scope | Исключить |

Источники: [Ethereum JSON-RPC](https://ethereum.org/developers/docs/apis/json-rpc/), [Execution API block tags](https://ethereum.github.io/execution-apis/api/methods/eth_getBlockByNumber/), [Geth pub/sub](https://geth.ethereum.org/docs/interacting-with-geth/rpc/pubsub), [ethclient](https://pkg.go.dev/github.com/ethereum/go-ethereum/ethclient).

Ethereum не предоставляет универсального стандартного JSON-RPC метода «все обычные переводы на адрес». Наблюдение за балансом и фильтрация ERC-20 логов эту задачу не решают. При одном известном адресе последовательный обход новых блоков прост, тестируем и не требует создания глобальной истории Ethereum.

### Финальность

- `latest`: наблюдаемая голова, может быть реорганизована даже при штатной работе.
- `safe`: более сильная гарантия, но условная; не эквивалент finalized.
- `finalized`: наиболее сильная доступная стандартная граница, не абсолютная гарантия при катастрофических нарушениях консенсуса.
- Фиксированное число подтверждений не эквивалентно PoS finality. Нельзя автоматически заменять finalized на latest/safe при ошибке RPC.

Для денежного отражения выбирать `finalized`. UI показывает, что сервис ждёт финализацию, а не создаёт впечатление сбоя. В тестовой сети допускается задержка десятки минут и остановка финальности. Не обещать точное время. Сканирование latest для отдельного UI pending необязательно и не должно изменять ledger.

Источники: [Ethereum PoS](https://ethereum.org/developers/docs/consensus-mechanisms/pos/), [Gasper](https://ethereum.org/developers/docs/consensus-mechanisms/pos/gasper/), [Ethereum Foundation — Glamsterdam](https://blog.ethereum.org/en/2026/12/01/glamsterdam-hoodi-reschedule). На Sepolia обновление Glamsterdam активировано 6 октября 2026 г.; использовать современные совместимые версии клиента, не старые tutorial-зависимости.

## 3. Реальная проверка RPC

17.12.2026 с рабочего Mac отправлены только read-only JSON-RPC запросы к двум публичным провайдерам. Оба ответили:

| Метод / значение | PublicNode | dRPC |
|---|---|---|
| `eth_chainId` | `0xaa36a7` | `0xaa36a7` |
| latest | 12357321 | 12357321 |
| safe | 12357265 | 12357265 |
| finalized | 12357236 | 12357236 |
| Полный finalized block | 167 tx | 167 tx |
| Receipt первой tx, status | `0x1` | `0x1` |
| Receipt txHash/blockHash совпадают | Да | Да |

Finalized hash совпал: `0xf225e87ffe3bc4f1a04b136b4376e754882663d2688d25cc8e6d9ef46753392f`. Timestamp головы 16:58:12 UTC, safe 16:45:48 UTC, finalized 16:39:48 UTC. Наблюдаемая разница latest–finalized составила 85 блоков и **18 мин 24 сек**. Это один снимок, не SLA и не измерение среднего времени финализации. Ни один из проверенных публичных переводов не является нашим тестовым депозитом. Доступность может измениться.

Endpoints: `https://ethereum-sepolia-rpc.publicnode.com` и `https://sepolia.drpc.org`. [Документация PublicNode](https://ethereum.publicnode.com/), [ChainList](https://chainlist.org/chain/11155111). Для воспроизведения:

```sh
curl -sS --max-time 10 https://ethereum-sepolia-rpc.publicnode.com \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}'
curl -sS --max-time 10 https://ethereum-sepolia-rpc.publicnode.com \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["finalized",false]}'
```

Основной endpoint достаточно использовать в MVP; второй — независимый по URL/оператору контрольный источник, однако независимость их backend-инфраструктуры не доказана. Не делать безусловный failover: сверять chain ID, сохранённый checkpoint hash, общий finalized блок на одинаковой высоте. Если резерв отстаёт, не продвигаться по нему выше его finalized head; при конфликте остановиться. Даже совпадение двух провайдеров не является криптографическим доказательством консенсуса.

## 4. Исследованные публичные проекты

Ниже — архитектурные референсы, не результаты полного аудита исходников и не гарантия отсутствия уязвимостей. Не копировать код без проверки лицензии и происхождения; при реализации предпочтительна собственная небольшая логика поверх проверенных библиотек.

| Проект | Что можно использовать | Почему не брать целиком |
|---|---|---|
| [go-ethereum](https://github.com/ethereum/go-ethereum) / [ethclient](https://pkg.go.dev/github.com/ethereum/go-ethereum/ethclient) | Типы блоков, транзакций, адресов, receipt; RPC, декодирование typed tx | Использовать как библиотеку; не запускать собственную ноду для стенда |
| [ADAMANT ETH-transactions-storage](https://github.com/Adamant-im/ETH-transactions-storage) | Ближайшая архитектура: RPC → блоки → PostgreSQL → checkpoint, адресный фильтр | Python, GPL-3.0, индексатор истории, не финансовый учёт |
| [Trezor Blockbook](https://github.com/trezor/blockbook) | Go, адресный индекс, синхронизация, обработка EVM, поддержка Sepolia | AGPL-3.0, RocksDB, крупная инфраструктура, значительно шире задания |
| [Blockscout](https://github.com/blockscout/blockscout) / [индексатор](https://github.com/blockscout/blockscout/blob/master/apps/indexer/README.md) | Catch-up/realtime pipeline и разделение fetch/import | Elixir, большой стек, индексатор, не matching/ledger |
| [Ethereum ETL](https://github.com/blockchain-etl/ethereum-etl) | Экспорт block/tx/receipt, backfill, построение контрольных датасетов | Python; аналитический ETL не обеспечивает проводки |
| [TigerBeetle](https://github.com/tigerbeetle/tigerbeetle) / [документация](https://docs.tigerbeetle.com/coding/system-architecture/) | Immutable transfers, дебет/кредит, идемпотентность, инварианты | Отдельная специализированная БД; order и checkpoint потребуют второй storage и согласования |
| [Formance Ledger](https://github.com/formancehq/ledger) | Идемпотентность, проверка конфликтующего содержимого, ledger DSL | V3 содержит Raft/Pebble; избыточен для двух счетов |
| [Blnk](https://github.com/blnkfinance/blnk) | Go, double entry, financial core | Самостоятельная платформа; не заменяет scanner |
| [Midaz](https://github.com/LerianStudio/midaz) | Многоактивный ledger и validation | Source-available Elastic License 2.0, не приравнивать к OSI open source; слишком большой |
| [Foundry/Anvil](https://github.com/foundry-rs/foundry) | Опциональный локальный Ethereum узел для дополнительных тестов | Не заменяет два реальных перевода Sepolia и PoS финализацию |

### Особенно важный результат чтения ADAMANT

В [ethsync.py ветки dev](https://github.com/Adamant-im/ETH-transactions-storage/blob/dev/ethsync.py) изучены `insert_txs_from_block`, стартовое восстановление и основной loop. В просмотренной версии:

1. После фильтрации tx receipt извлекается, но из него берётся `gasUsed`; успешный `status` перед INSERT не проверяется. Это недостаточно для нашего LED-04. Нельзя считать найденную tx успешным зачислением.
2. Верхняя высота берётся как `block_number - confirmation_blocks`, а не `finalized`.
3. На старте предусмотрены удаление строк последнего блока и rewind checkpoint. Для неизменяемого финансового журнала не переносим этот алгоритм: повтор должен быть безопасным без удаления начислений.
4. Положительные идеи: записи блока и checkpoint коммитятся вместе; фильтрация адресов перед receipt экономит запросы; используется параметризация SQL.

Это наблюдения об изученных ветках исходника, не обвинение проекта в нарушении его собственного контракта (он хранит историю, не обязательно только успешные финансовые события). Конкретные коммиты и лицензии нужно перепроверить, если когда-либо потребуется перенос кода. Аналогичный приём проверки не только README, но и фактического implementation следует применять к любой зависимости.

## 5. Выбор стека и версий

Рекомендуем Go 1.27 с актуальным security patch, `go-ethereum v1.17.11`, `pgx/v5 v5.13.0`, PostgreSQL 18.7 (зрелая поддерживаемая ветка; 19.0 также выпущен 19.11.2026), стандартные `net/http`, `html/template`, `embed`, `slog`, `math/big`. Версии библиотек подтверждены публичной документацией и Go proxy: обе требуют минимум Go 1.25.0. Локально реально обнаружены **Go 1.24.13 darwin/arm64 и Docker 29.1.3**. Поэтому до реализации обновить Go и зафиксировать patched toolchain; не откатывать библиотеку на устаревшую ради установленного Go. Docker daemon, загрузка образов и компиляция пока не проверены. Перед lock версии проверить security advisories, go.sum и доступность образа для ARM64. Не считать кандидатные версии окончательным lock без сборки и `govulncheck`.

Источники: [Go release history](https://go.dev/doc/devel/release), [Geth releases](https://github.com/ethereum/go-ethereum/releases), [Geth security](https://github.com/ethereum/go-ethereum/security), [pgxpool](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool), [Postgres versioning](https://www.postgresql.org/support/versioning/), [Postgres 18.7 release](https://www.postgresql.org/about/news/postgresql-187-1712-1616-1520-1425-and-19-rc-2-released-3442/).

### Почему PostgreSQL, а не SQLite или TigerBeetle

PostgreSQL позволяет атомарно сохранить порядок, deposit, проводку и checkpoint в одном хранилище; поддерживает row locking, точный NUMERIC, уникальные и частичные индексы, grants и согласованный read snapshot. SQLite тоже способен обеспечить атомарность, но имеет одного writer, signed int64 ограничен примерно 9.22 ETH в wei, а NUMERIC affinity может привести к REAL; использование decimal TEXT/BLOB требует дополнительных проверок. TigerBeetle лучше подходит для масштабного денежного ядра, но создаёт необходимость координации с метаданными другого хранилища. На данном стенде Postgres даёт наиболее объяснимую границу транзакции.

Источники: [SQLite transactions](https://www.sqlite.org/lang_transaction.html), [SQLite data types](https://www.sqlite.org/datatype3.html), [PostgreSQL numeric](https://www.postgresql.org/docs/18/datatype-numeric.html), [PostgreSQL isolation](https://www.postgresql.org/docs/18/transaction-iso.html), [constraints](https://www.postgresql.org/docs/18/ddl-constraints.html).

## 6. Предлагаемая структура приложения

```text
task-3-sepolia-ledger/
  cmd/ledger/main.go           # config, dependencies, lifecycle
  internal/config/             # validated startup config
  internal/chain/              # restricted read-only RPC adapter
  internal/scanner/            # sequential finalized polling + validation
  internal/ledger/             # matching, deposit and posting rules
  internal/postgres/           # transactions, SQL, checkpoints
  internal/httpapi/            # state / activation / health
  internal/httpapi/web/        # embedded templates, external JS/CSS
  migrations/                  # constraints, roles, schema
  testdata/rpc/                # versioned synthetic fixtures
  integration/                 # real Postgres tests
  evidence/                    # real Sepolia demonstration, no secrets
  Makefile, compose.yaml, README.md, .env.example
```

One process, single scanner worker, one DB. Внутренние интерфейсы узкие: `ChainID`, `HeaderByNumber`, `BlockByNumber`, `TransactionReceipt` (и при необходимости `CodeAt`). Нет интерфейса подписания, отправки или произвольного RPC proxy. Интерфейс репозитория выражает атомарные операции `ApplyBlock`, `ActivateOrder`, `ReadState`, а не разрозненные `IncrementBalance` / `CloseOrder` / `SaveCursor`, которые легко вызвать в неправильном порядке. Не нужны Kafka, Redis, отдельные сервисы, Kubernetes, сложный frontend или автоматические кошельки.

## 7. Детальный scanner и trust model

### Инициализация

- При первом старте проверить chain ID 11155111, корректность 20-byte адреса, выбрать явно настроенный start height до отправки денег. Для нового чистого стенда допустима инициализация от текущего finalized как anchor с сохранением высоты и hash; проверить, что переводы ещё не выполнялись. Не начинать с latest на каждом рестарте.
- Сохранить фиксированную идентичность сети, адрес, выбранную политику финальности, start height, checkpoint height/hash. При несовпадении конфигурации с БД отказ; оператор должен сознательно создать новый стенд.
- Проверить отсутствие кода у свежего receiver; использовать отдельный адрес, который не подписывает EIP-7702 делегирование, не отправляет исходящих tx. [EIP-7702](https://eips.ethereum.org/EIPS/eip-7702) позволяет EOA получить исполняемый делегированный код, поэтому термин EOA сам по себе недостаточен для вывода о чистом поступлении. Для контракта `to + value + status` не обязательно означает сохранение всей суммы на адресе. Полноценный учёт net asset movements вне scope.
- На старте сверить сохранённый checkpoint с RPC по высоте. Расхождение с уже зачисленной finalized историей → halted, без автоматического исправления/удаления.

### Цикл

```text
head = read finalized header (no unsafe fallback)
cursor = last committed block
for h = cursor.height + 1 .. head.height:
    block = read complete block h
    require height h and parentHash == cursor.hash
    candidates = []
    for (index, tx) in original block order:
        skip if tx.To == nil or tx.To != receiver
        skip if tx.Value == 0
        reject malformed amount or inconsistent tx identity
        receipt = read receipt(tx.Hash)
        require matching txHash, blockHash, blockNumber, txIndex
        if receipt.status == 0: continue
        if receipt.status != 1 or receipt missing: reject block
        candidates.append(verified deposit)
    DB.ApplyBlock(expected cursor, block, candidates)
    advance only after committed state is observed
```

`HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))`, `BlockByNumber`, `TransactionReceipt` из go-ethereum — кандидаты конкретного API. Статус receipt 0 означает корректно наблюдаемый неуспех, а не RPC error; null/timeout/malformed response не равно failure транзакции. Не пропускать блок при недоступности receipt. Сравнить `receipt.TransactionIndex` с порядком в block tx list, `receipt.TxHash`, `BlockHash`, `BlockNumber`, тип receipt с типом tx при необходимости. Проверить signed tx hash и при хранении `from` получать/проверять через signer go-ethereum для поддерживаемых типов; не принимать произвольную строку отправителя за доказательство. Отдельно учесть self-transfer: адрес отправителя совпадает с receiver — это не новый внешний депозит; в учебной модели receiver ничего не отправляет, а обнаружение исходящей tx/делегированного кода должно дать диагностический сигнал, а не молча считаться пополнением.

Жёсткая граница доверия: receipt и header с одного RPC могут быть согласованно подделаны. TLS, chain ID, сравнение hash полей и parent link уменьшают риск ошибок и неправильного endpoint, но не подтверждают canonical consensus. При усилении проверок: доверенный anchor/genesis, сравнение finalized header у независимых источников на общей высоте, проверка transaction trie root и receipts root через `types.DeriveSha`/trie при получении всех receipt; это проверяет согласованность с доверенным header, но не его финальность. Для промышленного решения собственная проверяющая execution+consensus нода или проверяемый light-client trust model. Источники: [Ethereum blocks](https://ethereum.org/developers/docs/blocks/), [go-ethereum core/types](https://pkg.go.dev/github.com/ethereum/go-ethereum/core/types).

### Ошибки и эксплуатация

Стартовые значения для стенда (не результат нагрузочного теста): head poll 8–12 секунд; per-RPC timeout 10 секунд, общий block budget ограничен; retry экспоненциально 1–30 секунд с jitter, соблюдать Retry-After, не busy-loop. Лимит размера RPC response и конечная concurrency, сначала последовательная обработка. При временной недоступности RPC scanner degraded, UI показывает последний подтверждённый snapshot; при нарушении непрерывности/конфликте hash halted. На graceful shutdown отменять context и ждать окончания транзакции; не advance cursor вручную. История длиннее retention провайдера требует явного восстановления доступного диапазона, а не пропуска. Метрики: cursor, latest/finalized height и timestamps, lag, время последнего успешного блока, число RPC errors/retries, подтверждённые deposits, duplicates, unrecognized, integrity errors. Не включать секреты или всю ошибку URL в лог.

## 8. Денежная модель

Три технических счёта (только два пользовательских): `assets:sepolia_eth` — дебетовая сторона, `liabilities:client` и `liabilities:unrecognized` — кредитовая сторона (условные обязательства учебного учёта). Один accepted deposit = одна сбалансированная запись debit/credit на равную сумму. Можно хранить одну строку transfer с двумя account IDs и одной amount, как в TigerBeetle, вместо двух независимых строк, которые могут разойтись. Балансы видимых счетов вычисляются SUM по неизменяемым postings. Это внутренний учебный journal входящих поступлений, не полный бухгалтерский учёт и не утверждение о реальном состоянии кошелька.

| Событие | Дебет активов | Кредит клиента | Кредит нераспознанных |
|---|---:|---:|---:|
| 0.01 ETH с подходящим поручением | 0.01 | 0.01 | 0 |
| 0.02 ETH без поручения | 0.02 | 0 | 0.02 |
| Итог | 0.03 | 0.01 | 0.02 |

Хранить `wei`: 0.01 = `10000000000000000`, 0.02 = `20000000000000000`, 0.03 = `30000000000000000`. `float64`, JS Number, преобразование в int64 недопустимы для общего ETH amount. JS max safe integer ~9e15 меньше 0.01 ETH в wei. В Go использовать `math/big.Int` с defensive copy, проверкой >0 и bit length <=256. В PostgreSQL использовать NUMERIC и домен с явно проверяемой целочисленностью `VALUE = trunc(VALUE)` и диапазоном 1..2^256−1; допустим также NUMERIC(78,0) с обязательной проверкой формата до insert, поскольку PostgreSQL округляет дробную часть при заданном scale. Явно исключить NaN/±Infinity и NULL (один CHECK не исключает NULL). Точные bounds определяют допустимую величину отдельного deposit, агрегированный баланс может быть больше — использовать unbounded NUMERIC SUM, либо отдельно задать и проверить cap. В JSON передавать amountWei строкой; форматировать десятичным делением на 10^18 без float. Для данного ТЗ amount заказа фиксирован 0.01 ETH сервером.

## 9. Данные и атомарность

| Таблица | Поля и ограничения (проект) |
|---|---|
| `scanner_state` | Singleton, chain ID, address, start, last height/hash, policy; стабильная строка для lock |
| `orders` | UUID, address/chain, fixed amount, active/closed, activation height/hash, matched_deposit_id; CHECK state/match shape, unique partial index на active, unique match |
| `deposits` | PK `(chain_id,tx_hash)` или ID + unique chain/hash, block/hash/index, from/to, amountWei; уникальность `(chain_id,block_number,tx_index)`; bytea length checks для hash/address |
| `postings` | UNIQUE/PK deposit ID, debit account, credit account, amount можно получать через FK на immutable deposit; допустимые фиксированные счета |
| `audit_events` | События активации/закрытия, начисления и integrity failures, ссылки на объект и timestamp, без секретов |

Ограничения: unique deposit и posting не гарантируют существование posting для каждого deposit сами по себе. Полнота обеспечивается единой транзакцией приложения и тестом reconciliation; при необходимости усилить deferred constraint trigger. Межтабличные правила нельзя имитировать обычным PostgreSQL CHECK с SELECT. Не хранить дублированную amount без согласования: одна сумма-источник или составной FK. Приложение не owner БД. Runtime role имеет SELECT/INSERT для immutable таблиц, ограниченный UPDATE только orders/scanner_state; нет DELETE/TRUNCATE/DDL. Миграции используют отдельную роль. Backup/restore проверить на сохранении cursor и invariant; привилегированный DBA всё ещё может изменять БД, журнал не становится tamper-proof только от grants.

### Одна транзакция на блок (выбранный вариант)

1. Загрузить и полностью валидировать block и receipt **вне DB transaction**.
2. BEGIN, `SELECT ... FOR UPDATE` стабильной строки `scanner_state`. Сравнить ожидаемый cursor; если другой worker уже обработал этот блок, перечитать состояние и не продвинуть его назад; если не совпадает continuity, откатиться/остановиться.
3. Для каждого candidate в tx_index order выполнить insert deposit через unique key, `ON CONFLICT DO NOTHING RETURNING ...`. Если существующая запись совпадает по immutable payload, не выполнять повторно side effects; конфликтующий hash/payload — integrity failure. Не скрывать посторонние unique violations общим DO NOTHING. Для точного replay сравнивать факты, а не только hash.
4. Найти одно подходящее active order, выбрать credit account, записать balanced posting. Закрыть order только условным `UPDATE ... WHERE state='active'` с проверкой числа изменённых строк. Сохранить matched_deposit_id. При любом сбое ROLLBACK всего блока.
5. Обновить checkpoint height/hash, сохранить business audit, COMMIT.

Даже пустой блок обновляет checkpoint. При потерянном ACK от COMMIT состояние неизвестно: перечитать БД по cursor/deposit identity, не выполнять повторный increment. При restart — следующий сохранённый блок. Параллельное чтение и второй scanner не должны приводить к double credit: DB lock и unique keys — независимые уровни защиты. Режим `READ COMMITTED` достаточен **только если** все mutators (включая order activation) соблюдают общий lock protocol; `SERIALIZABLE` плюс retry всего transaction — альтернатива. Для UI получать согласованный snapshot одной SQL statement или read-only REPEATABLE READ transaction. Не собирать balance, order и deposits независимыми запросами с разными MVCC snapshots.

Источники: [PostgreSQL explicit locking](https://www.postgresql.org/docs/18/explicit-locking.html), [transaction isolation](https://www.postgresql.org/docs/18/transaction-iso.html), [TigerBeetle data modeling](https://docs.tigerbeetle.com/coding/data-modeling/), [Formance idempotency](https://github.com/formancehq/ledger/blob/main/docs/technical/architecture/subsystems/admission/idempotency.md).

### Matching и гонка активации

Заказ создаётся только по серверной сумме и адресу. Перед activation получить актуальную canonical latest head (не finalized cursor): если старый перевод был mined до активации, но ещё не финализирован, он не должен закрыть новое поручение. Сохранить activation height/hash, `state=active`. Все mutators сериализуются на singleton DB row. После успешного commit UI разрешает пользователю отправить перевод; правило eligibility: `deposit.block_number > activation_height`, точные address/amount и активное состояние. При обнаружении нескольких подходящих в одном блоке первый по tx_index закрывает, остальные unrecognized. Остальные причины отсутствия соответствия можно сохранять как enum (NO_ACTIVE_ORDER, AMOUNT_MISMATCH, BEFORE_ACTIVATION).

Ограничение: между RPC снимком и DB commit есть небольшое окно; latest может реорганизоваться. Высота — явная граница выбранной политики, не точное доказательство времени отправки пользователем. Поручение, созданное после включения tx в тот же блок, не должно сопоставляться с этим блоком. В промышленном продукте нужны выделенные адреса на заказ/клиента или сильный платежный идентификатор; одинаковая сумма на публичный адрес не доказывает личность отправителя. Нет необходимости добавлять реальную идентификацию клиентов в это ТЗ. Для учебного прогона вручную соблюдается порядок: дождаться UI active, отправить первый, дождаться closed, отправить второй.

## 10. Угрозы и проверяемые меры

| Приоритет | Угроза | Контроль | Проверка |
|---|---|---|---|
| P0 | Replay, race, duplicate credit | Unique keys, common lock, immutable journal, atomic cursor | 100 параллельных повторов; баланс тот же |
| P0 | Wrong recipient, zero, failed tx | 20-byte compare, positive wei, matching receipt + status | Negative fixtures |
| P0 | Потерянный блок, timeout, null receipt | Strict height/hash continuity, retry same block | Fault injection, empty blocks, backfill |
| P0 | Crash между deposit/posting/order/cursor | Один DB commit, restart from cursor | Ошибка/kill на каждой границе, повтор |
| P0 | Wrong network/DB config | Chain ID, persisted identity, config validation | Mainnet ID/changed address => reject |
| P0 | Ошибка финансовой точности | Exact wei, range checks, string JSON | Fuzz и boundary tests |
| P0 | Старый депозит закрывает новый заказ | Activation height rule | Late finalized tx before activation |
| P1 | Скомпрометированный RPC | HTTPS, fixed allowlisted URL, optional corroboration, fail closed | Mismatch tests; доверие явно ограничено |
| P1 | Cross-origin/CSRF/DNS rebinding | Bind loopback, Host allowlist, origin checks, JSON only, POST only | Hostile Host/Origin, form POST |
| P1 | XSS/injection | html/template, textContent, CSP, fixed explorer origin, parameterized SQL | Malicious inputs, request fixtures |
| P1 | Утечка секрета | env/config, no keys, sanitized errors/logs, no credentials in UI | Log/secret tests; gitleaks |
| P1 | DB privilege abuse | Migration/runtime roles, least privileges | UPDATE/DELETE journal fails for runtime |
| P1 | DoS, provider limits | Timeouts, body/response limits, retries, bounded requests | 429, stalled RPC, oversized payload |
| P1 | Ошибочная зависимость | Pin toolchain/modules/images, scan, review | govulncheck, SBOM, clean build |

### HTTP / UI

`GET /api/state`: consistent snapshot, address, active order, deposits with hashes/block numbers/status/account, two balances as strings, scanner health and finalized lag. `POST /api/orders`: only activation, strictly limited JSON schema; server-defined receiver/amount, no hash/amount/recipient override. 409 for conflicting active order; stable request ID/idempotency key can distinguish retry from new order. Repeated UI POST after timeout must not create unintended new order. `GET /healthz` (liveness) and readiness/sync status separately. No API manual credit, no transaction hash input, no arbitrary RPC forwarding, no reset/debug endpoint, no withdrawal.

Loopback `127.0.0.1`; do not bind publicly or publish DB port by default. Local browser access is not equivalent to auth: malicious website may reach localhost. Validate Host and Origin/Fetch Metadata, use Go `http.CrossOriginProtection` (since Go 1.25) plus strict expected content type and body limit. No wildcard CORS. Disable caching for state, set CSP (self assets, no inline JS, `frame-ancestors 'none'`), X-Content-Type-Options, `Referrer-Policy`; use `html/template` escaping and `textContent` rather than `innerHTML`. For explorer construct fixed base `https://sepolia.etherscan.io/tx/` + validated 32-byte hash, new tab `rel=noopener noreferrer`. No wallet-connect integration needed. Remote access would require explicit authentication/authorization/TLS and tenant separation, outside current assignment.

### Secret and audit handling

Only test address and public tx hash in UI; wallet key or seed must never enter service, prompts, repository, environment or logs. RPC secret, DSN and auth headers redact; provider URLs may contain key in path. Separate public config example from local ignored credentials. Log state transition with event type, order ID, chain, deposit hash, block, reason, timestamp and result. Structured logs, no whole RPC payload/headers, no unbounded attacker strings; failed integrity checks observable. Journal audit rows and business effects atomic; failures outside DB logged separately. Database backups with restricted access; no claim of immutability against administrator.

Reference controls: [OWASP ASVS 5.0](https://asvs.owasp.org/), [OWASP CSRF](https://cheatsheetseries.owasp.org/cheatsheets/Cross-Site_Request_Forgery_Prevention_Cheat_Sheet.html), [OWASP Logging](https://cheatsheetseries.owasp.org/cheatsheets/Logging_Cheat_Sheet.html), [Go net/http](https://pkg.go.dev/net/http#CrossOriginProtection), [NIST SSDF 1.1](https://csrc.nist.gov/Pubs/sp/800/218/Final). Это добровольные практики безопасной разработки, а не заявление о сертификации/соответствии финансовому регулированию; вариант 3 не требует выполнения требований другого задания.

## 11. Тестовая стратегия и критерии

| ID | Проверка | Ожидается |
|---|---|---|
| T01 | Activate, 0.01 incoming success | closed, client=1e16 wei, unrecognized=0 |
| T02 | 0.02 без active | client=1e16, unrecognized=2e16 |
| T03 | Replay T01/T02 после рестарта | те же balances, два deposits/two postings |
| T04 | Failed tx; чужой to; nil to; zero | нет зачисления; корректно валидный блок обработан |
| T05 | Wrong chain ID, changed receiver, invalid start | refusal before processing |
| T06 | Missing receipt, null block, wrong receipt hash/height/index/status | no commit, retry/diagnostic |
| T07 | Block gap, parent/hash mismatch | halted, no cursor advancement |
| T08 | Timeout, 429, provider outage and recovery | bounded retry, resume same height |
| T09 | DB error после insert/closing/posting/cursor | atomic rollback; successful replay once |
| T10 | Lost commit acknowledgement | reread state; no extra postings |
| T11 | 100 concurrent same-deposit attempts / two workers | one posting, one closure; no cursor regression |
| T12 | Two same-amount tx same block | first matching by tx index; second unrecognized |
| T13 | Before-activation mined but later finalized | unrecognized; no close |
| T14 | 0.0099 / 0.0101 ETH, no active order | unrecognized exact amounts |
| T15 | Fuzz amount parser, uint256 max, max+1, decimal/NaN/negative | exact or rejected, no panic |
| T16 | Parallel state reads and block commits | consistent snapshot, sum invariant |
| T17 | Runtime DB role attempts delete/update ledger | denied |
| T18 | Cross-origin POST, Host mismatch, malformed/oversize JSON, duplicate requests | rejected or idempotent |
| T19 | RPC/DB credentials in errors | no secret leakage |
| T20 | Deterministic fixtures from start vs replay | identical business state |
| T21 | Real Sepolia happy path 2 transfers | documented evidence; not substitute with fixtures |

Unit tests: amount, candidate validation, pure matching, configuration, HTTP handlers; httptest for JSON-RPC fixtures. Integration: real PostgreSQL in Docker/testcontainers (not only mock), test concurrent locking, rollback, migrations/grants, restart durability; exercise negative paths and lost ACK simulation where feasible. Fuzz Go parsers and state transitions with conservation invariant. Additional Anvil local EVM can exercise contract revert and real receipt but is optional; the real two Sepolia transfers remain mandatory.

`make check` should cover `go test ./...`, `go test -race ./...`, `go vet ./...`, tagged integration tests, `govulncheck ./...`; format and reproducible dependency validation, plus gitleaks and optional pinned static analysis (gosec/staticcheck) and container scan (Trivy). No claim that scanner passes before running; avoid meaningless 100% coverage target; prioritize P0 acceptance scenarios. Sources: [Go security](https://go.dev/doc/security/best-practices), [govulncheck](https://go.dev/doc/security/vuln/), [testcontainers-go](https://github.com/testcontainers/testcontainers-go), [Gitleaks](https://github.com/gitleaks/gitleaks), [Trivy](https://github.com/aquasecurity/trivy).

## 12. План реальной демонстрации

1. Создать новый учебный sender и отдельный receiver в тестовом кошельке вне сервиса; не использовать основной wallet. Убедиться, что сеть Ethereum Sepolia L1 (11155111), не Arbitrum/OP/Base Sepolia.
2. Получить минимум 0.03 Sepolia ETH + gas на sender. Практическая цель около 0.05–0.1 тестового ETH, если доступно бесплатно; фактические комиссии кошелёк оценивает перед отправкой. Не пополнять receiver через faucet, иначе будет отдельное реальное unrecognized поступление. Не покупать test ETH и не передавать seed/ключ.
3. Официальный список [Sepolia faucets](https://ethereum.org/developers/docs/networks/#sepolia): Google Cloud Web3, Alchemy, Chainstack, Infura, QuickNode, PoW Faucet. Условия/лимиты faucet динамические, получение не проверялось; сначала попробовать несколько из официального списка. Проверить sender balance в кошельке.
4. Настроить новый стенд с receiver/start height, запустить до первого перевода, убедиться scanner ready и два баланса 0. Создать order 0.01, дождаться отображения active.
5. Внешним кошельком отправить ровно 0.01 ETH. Не передавать hash сервису. Дождаться finalized и автоматического обнаружения; сверить explorer link/receipt, closed, client 0.01, unrecognized 0.
6. Без создания нового order отправить 0.02 ETH. Дождаться finalized; client 0.01, unrecognized 0.02. Сохранить tx hash, block numbers/hashes, подтверждённое состояние API и снимок экрана. Повторно запросить/обработать fixture или контролируемо провести replay через внутренний тестовый harness — без public reset/credit API.
7. Перезапустить приложение и БД с сохранённым volume, проверить cursor и balances. Сохранить фактические команды/вывод, негативные тесты, limitations и краткий отчёт использования ИИ.

Evidence: `evidence/sepolia-run.md` с датой, chain ID, public address, обоими hashes, фактическими состояниями до/после и explorer URLs, версиями сборки и командами проверки. Без секретов; только после реального выполнения. Снимки настоящих переводов нельзя подменять fixture или сгенерированным изображением.

## 13. Приоритеты реализации

**P0 (до любой демонстрации):** toolchain update/lock; миграции с точными типами, constraints, роли; immutable posting + atomic ApplyBlock; matching/activation policy; finalized scanner с recovery; localhost UI; реальная DB/fixture matrix; два Sepolia перевода.

**P1 (существенно повышает качество):** независимая RPC corroboration, conflict detection, согласованный snapshot, retry fault tests, runtime grants, secure HTTP headers, vulnerability and secret checks, подробный README/evidence.

**P2 (только если действительно нужно):** Anvil, metrics endpoint, transaction/receipt root integrity check, дополнительные тесты отказов. Не добавлять streaming platform, high-availability orchestration, cross-chain, HSM, MPC или полноценный промышленный ledger в учебный проект.

На защите ключевой аргумент: стандартный RPC + точный финансовый журнал + атомарный checkpoint дают простой объяснимый путь от наблюдаемого факта в blockchain до начисления с проверяемым exactly-once **эффектом в DB**. Это не exactly-once доставка по сети: запросы и блоки могут повторяться. Важнее продемонстрировать строгие инварианты и реальные сбои/восстановление, чем число технологий. Предложенные решения пока не утверждены пользователем и не являются результатом проверки реализованного кода. Исходная SPEC остаётся базовой; данный файл — материал для следующей итерации спецификации.

## Дополнение: выводы повторного implementation/security review — 28.12.2026

### Activation head quorum

`latest` — это оперативный head, а не finalized checkpoint. Поэтому его нельзя использовать как доказательство включения депозита или для движения ledger cursor. Для создания нового поручения latest допустим только как консервативная граница eligibility: выбирается максимальная высота двух endpoint, затем оба endpoint повторно запрашивают один и тот же numbered header. Hash этого header должен совпасть с hash исходного latest sample. Если endpoint не видит выбранную высоту, возвращает другой hash или head изменился между запросами, активация отклоняется. Это уменьшает риск принятия cutoff по одному ошибочному RPC, но не превращает два RPC в консенсусный light client: общая инфраструктура, общий upstream или сговор остаются trust assumption.

Источник по block tags и параметрам `eth_getBlockByNumber`: [Ethereum JSON-RPC documentation](https://ethereum.org/en/developers/docs/apis/json-rpc/#eth_getblockbynumber). Для production trust anchor предпочтителен собственный execution + consensus client либо независимо проверяемое доказательство финальности.

### Независимая проверка trie commitments

Для transaction/receipt roots следует использовать консенсусно-совместимую реализацию Ethereum, а не самодельную сериализацию. Go Ethereum `types.DeriveSha` вычисляет trie hash для transactions, receipts и withdrawals; код проекта повторно выводит transaction/receipt roots и сравнивает их с roots в согласованном header. Это подтверждает соответствие полученного payload commitment-у header, но само по себе не является проверкой всей консенсусной валидности блока.

Источники: [go-ethereum `core/types`](https://pkg.go.dev/github.com/ethereum/go-ethereum/core/types), [реализация hashing.go](https://github.com/ethereum/go-ethereum/blob/master/core/types/hashing.go).

### PostgreSQL SECURITY DEFINER и audit reconciliation

PostgreSQL прямо рекомендует для `SECURITY DEFINER` задавать безопасный `search_path`, помещая `pg_temp` последним, и явно отзывать default `EXECUTE` у `PUBLIC`, затем выдавать его адресно. Миграции 009–010 применяют этот шаблон: прежний reconciliation скрыт за helper-функцией, runtime-роли получают только общий wrapper `ledger.reconcile()`. В wrapper добавлены проверки, которые ранее отсутствовали: сохранённый activation quorum anchor должен соответствовать двум provider heights и source; metadata `ORDER_ACTIVATED` должна совпадать с order; `LEDGER_INITIALIZED` должен единственным событием подтверждать durable chain identity/recipient/anchor.

`observedAt` в JSON metadata — недоверенный текст при reconciliation. Проверка `pg_input_is_valid` и cast находятся в одной ветке `CASE`: полагаться на порядок вычисления отдельных `AND`-предикатов PostgreSQL нельзя. Некорректное значение поэтому превращается в обычный invariant mismatch, а не может прервать весь reconciliation исключением при cast. Миграция 010 закрепляет это поведение; integration regression проверяет строку `not-a-timestamp`.

Источники: [PostgreSQL 18 CREATE FUNCTION — SECURITY DEFINER](https://www.postgresql.org/docs/18/sql-createfunction.html), [PostgreSQL 18 data validity functions](https://www.postgresql.org/docs/18/functions-info.html).

### Остаточные ограничения

- Два независимых RPC — defense-in-depth, но не криптографическое доказательство Ethereum finality.
- JSON-RPC block/receipt payloads должны проверяться по header commitments; `eth_getBlockReceipts` удобен как bulk API, но поддержка и лимиты зависят от конкретного provider/client. Нельзя считать один успешный RPC response доверенным без root verification.
- PostgreSQL reconciliation обнаруживает выбранные нарушения и согласованные изменения критических полей, но не является WORM/внешним независимым audit log: владелец БД или скомпрометированный migrator может переписать данные и функции. Для production нужны внешняя выгрузка/подпись audit checkpoints, immutable retention и независимый мониторинг.
- Полная production готовность по-прежнему требует live Sepolia теста с двумя контролируемыми переводами, проверки независимости RPC upstream, backup restore rehearsal и внешнего security review.
