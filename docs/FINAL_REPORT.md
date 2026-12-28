# Итоговый отчёт — Project 3: Sepolia Ledger

**Срез:** 28 декабря 2026 г.

**Область:** вариант 3 — «Из перевода в Sepolia в учебный учёт».

**Репозиторий:** [`sirdont0/sepolia-ledger`](https://github.com/sirdont0/sepolia-ledger), private.

**Итог:** 44 PASS / 1 PARTIAL / 0 BLOCKED по матрице T01–T45. Единственный частичный пункт — T39: внешняя независимая экспертиза и production controls не проводились.

## Цель и результат

Go-сервис самостоятельно обнаруживает успешные входящие переводы нативного тестового ETH в Ethereum Sepolia и ведёт два учётных счёта: клиентский и нераспознанных поступлений. Первый подходящий перевод `0.01 ETH` закрывает активное поручение; последующий `0.02 ETH` без нового поручения относится к нераспознанным поступлениям.

Оба обязательных перевода выполнены во внешнем тестовом кошельке. Перед первым переводом Sender получил `0.05 ETH` через faucet — этого хватало на два перевода и комиссии. Transaction hashes не передавались сервису: их обнаружил scanner.

## Сверка с исходным заданием

| Требование | Реализация и результат | Доказательство |
|---|---|---|
| Одна сеть Sepolia, один актив — native ETH | Chain ID `11155111`, native ETH only | `SPEC.md`, `FINAL_SPEC.md` |
| Собственный адрес для приёма | Отдельный пассивный Receiver | [Live results](SEPOLIA_LIVE_RESULTS.md) |
| Автоматическое обнаружение через RPC; hash появляется после обнаружения | Последовательный finalized scanner через PublicNode и Tenderly Sepolia; ручной ввод hash отсутствует | T16–T25, T40–T42 |
| Экран с адресом, поручением, поступлениями и остатками | Один локальный экран; проверен browser E2E | T28–T32, `make test-browser` |
| `0.01 ETH` по активному поручению → клиентский счёт | PASS в Sepolia; поручение закрыто | [Транзакция](https://sepolia.etherscan.io/tx/0x188e4bfe952bc964444f130f88df0a420d4cd0c055e7cf2642846f830341563d), блок `12427349` |
| После закрытия поручения `0.02 ETH` → нераспознанные | PASS в Sepolia; клиентский остаток не изменился | [Транзакция](https://sepolia.etherscan.io/tx/0xfc4ba8414973891a52809fd5c08f87dbf2488fac805f15e555611bfe61786f07), блок `12427435` |
| Повторное чтение не меняет остатки | Повторное применение обоих live-блоков вернуло `replay`; ledger snapshot и audit count не изменились | T08–T09, [replay evidence](SEPOLIA_LIVE_RESULTS.md) |
| Чужой адрес не зачисляется | Реальный перевод `1 Wei` на другой адрес не создал депозит | [Транзакция](https://sepolia.etherscan.io/tx/0x518f8ed66e5cc7ffe6d809062d895103e5e6384af10006508a4f7f11b47c84f9), блок `12427351` |
| Неуспешная транзакция не зачисляется | Проверено на подписанных synthetic fixtures; отдельный failed transfer в Sepolia не отправлялся | T18–T20 |
| После рестарта учёт сохраняется | После restart сервис вернулся в `READY`, API сохранил hashes, закрытое поручение и остатки | [Live results](SEPOLIA_LIVE_RESULTS.md) |
| Сервис не хранит ключи и не отправляет переводы | В приложении нет wallet signing/send API; отправка выполнена вручную внешним кошельком | `FINAL_SPEC.md`, T20/T28/T38 |

## Реальные транзакции Sepolia

| Событие | Блок | Сумма | Ссылка |
|---|---:|---:|---|
| Faucet → Sender | `12427241` | `0.05 ETH` | [Faucet transaction](https://sepolia.etherscan.io/tx/0x78aed5224620c827b77d7d66db3ca60254333c0abb4deba7e983d84ae1a0e356) |
| Sender → Receiver, поручение активно | `12427349` | `0.01 ETH` | [Client deposit](https://sepolia.etherscan.io/tx/0x188e4bfe952bc964444f130f88df0a420d4cd0c055e7cf2642846f830341563d) |
| Sender → другой адрес | `12427351` | `1 Wei` | [Unrelated transfer](https://sepolia.etherscan.io/tx/0x518f8ed66e5cc7ffe6d809062d895103e5e6384af10006508a4f7f11b47c84f9) |
| Sender → Receiver, без нового поручения | `12427435` | `0.02 ETH` | [Unrecognized deposit](https://sepolia.etherscan.io/tx/0xfc4ba8414973891a52809fd5c08f87dbf2488fac805f15e555611bfe61786f07) |

Оба RPC в исходном live-прогоне подтвердили сеть, блоки, получателей, суммы и успешные receipts. После обработки `make reconcile` показал 2 депозита, 2 проводки, asset total `0.03 ETH`, client `0.01 ETH`, unrecognized `0.02 ETH` и нулевые счётчики расхождений. После restart состояние сохранилось. Повторное применение блоков `12427349` и `12427435` на изолированной копии PostgreSQL не изменило postings, order, balances, cursor или audit count.

## Архитектура и ключевые решения

- **Go modular monolith:** отдельные пакеты chain, scanner, domain, PostgreSQL и HTTP API; без преждевременного разделения на микросервисы.
- **Два read-only RPC и finalized polling:** восстановление от durable cursor, проверка chain identity, согласования заголовков и локальная проверка transaction/receipt roots.
- **PostgreSQL вместо in-memory:** одна транзакция на block/deposit/posting/order/audit/cursor; unique constraints, replay и сохранение состояния после рестарта.
- **Double-entry и точная арифметика:** целые Wei/`numeric`, сбалансированные проводки, reconciliation; `float` не используется.
- **Least privilege:** отдельные DB-роли, закрытые routines, checksum миграций, ограниченные grants и разделённые operator-команды.
- **Fail-closed:** временная ошибка RPC/БД не трактуется как повреждение журнала; доказанное нарушение целостности приводит к durable `HALTED`.
- **Минимальная поверхность UI:** один локальный экран, Host/Origin/CSRF checks, CSP, no-store и безопасный DOM.

Альтернативы, ограничения и rationale подробно разобраны в [`FINAL_SPEC.md`](../FINAL_SPEC.md) и [`RESEARCH.md`](../RESEARCH.md). Поэтапная история реализации — в [`IMPLEMENTATION_JOURNAL.md`](IMPLEMENTATION_JOURNAL.md).

## Проверки и результаты

| Проверка | Результат |
|---|---|
| `make check` | PASS, exit 0: format, module verify, vet, unit/race/fuzz, PostgreSQL integration/fault injection, synthetic E2E, recovery, security scanners, Docker build и SBOM |
| `make verify-chain` | PASS, exit 0: 4 319 / 4 319 сохранённых finalized-блоков, anchor `12427130`, cursor snapshot `12431449` |
| `make reconcile` | PASS: 2 депозита, 2 проводки, активы `0.03 ETH`, нулевые mismatch counters |
| `make test-browser` | Последний завершённый прогон — PASS: UI activation/restart, viewport `390×844`, exact Wei, pagination, hostile fixture, stale-heartbeat gate, 0 console errors/warnings. Более поздний повтор после live-demo остановился до UI-тестов из-за недоступности публичного RPC-A; подробности — в `VERIFICATION.md`. |
| `LEDGER_AUDIT_STRESS_BLOCKS=2000 make test-audit` | PASS, exit 0: 2 000 блоков / 16 000 депозитов, 7 801 согласованный snapshot, 31.758 с; 16 006 записей прочитаны без пропусков и повторов |
| `LEDGER_AUDIT_SOAK_SECONDS=180 make test-soak` | PASS, exit 0: 180 секунд steady-state, 180 дополнительных блоков / 1 440 депозитов, 6 RPC outage/recovery циклов; bounded heap/goroutines/DB pools |
| `make test-recovery` | PASS: pg_dump/pg_restore, snapshot/reconciliation equality, scanner продолжает работу с восстановленного cursor |
| `make test-operator-backup` | PASS: реальные backup/restore команды, SHA-256 sidecar и отклонение повреждённого/отсутствующего sidecar |
| Security checks | PASS в сохранённом полном прогоне: Staticcheck, Gosec, Gitleaks, Govulncheck source + binaries, Trivy filesystem/image; CycloneDX SBOM |

Подробные команды, даты, логи и T01–T45: [`VERIFICATION.md`](VERIFICATION.md). Локальные отчёты и SBOM исключены из Git и создаются повторно командами проекта.

## Частичные проверки и остаточные риски

- **T39 — PARTIAL.** Внутренний read-only review выполнен, замечания проверены и соответствующие регрессии добавлены. Внешняя независимая экспертиза, production controls и сертификация не проводились.
- **T42 — PASS после восстановления RPC-B.** Исторические запросы к dRPC периодически не возвращали заголовки; secondary endpoint переключён на Tenderly Sepolia, а read-only `verify-chain` получил bounded concurrency в 4 блока с последовательной проверкой chain continuity и PostgreSQL evidence. Полный диапазон завершён: 4 319/4 319 блоков от anchor `12427130` до cursor snapshot `12431449`.
- **Runtime после восстановления:** `rpc-smoke` подтвердил finalized height `12431505` (`271` транзакция, receipts verified). Scanner `READY`, cursor `12431505`, `integrityError=null`; `/healthz` и `/readyz` — HTTP 200. `make reconcile`: 2 депозита, 2 проводки, `0.01 ETH` клиенту и `0.02 ETH` на нераспознанном счёте, активы `0.03 ETH`, все mismatch counters равны нулю. PostgreSQL volume, cursor и финансовые записи не сбрасывались и не редактировались вручную.

Проект не покрывает mainnet, ERC-20, internal transfers/traces, gas accounting, withdrawals, автоматический reorg rollback, custody/MPC/HSM, KYC, удалённую многопользовательскую IAM и независимую consensus/light-client verification. Два RPC — доверительная модель, а не доказательство консенсуса. Сопоставление по адресу и сумме не идентифицирует плательщика. Это учебный MVP, а не production SLA или юридическая/регуляторная сертификация.

## Повтор демонстрации

- [Runbook: настройка кошельков, faucet, два перевода и проверки](SEPOLIA_DEMO.md)
- [Фактические live results и transaction hashes](SEPOLIA_LIVE_RESULTS.md)
- [Поэтапный журнал реализации](IMPLEMENTATION_JOURNAL.md)
