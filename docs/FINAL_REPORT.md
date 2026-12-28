# Итоговый отчёт — Project 3: Sepolia Ledger

**Срез:** 28 декабря 2026 г.
**Область:** только вариант 3 из `../Тестовое задание.md`.
**Статус:** инженерный MVP и автоматические проверки готовы; два обязательных on-chain перевода ещё не выполнены.

**Исходный код:** [sirdont0/sepolia-ledger](https://github.com/sirdont0/sepolia-ledger) — private repository.

## Цель

Go-сервис автоматически обнаруживает успешные входящие переводы нативного ETH в Ethereum Sepolia и отражает их в двух учебных счетах: клиентском и счёте нераспознанных поступлений. Для первого подходящего перевода `0.01 ETH` закрывается активное поручение; последующий перевод `0.02 ETH` без нового поручения направляется в нераспознанные поступления.

## Архитектура и ключевые решения

- Go modular monolith с отдельными пакетами scanner, chain, domain, PostgreSQL и HTTP API.
- Два read-only RPC, проверка chain ID/genesis, согласование заголовков, локальная проверка transaction/receipt roots и `receipt.status`.
- Последовательный finalized polling с durable checkpoint и без ручного ввода transaction hash.
- PostgreSQL: immutable double-entry journal, точные целые Wei, уникальные ограничения, идемпотентность, атомарная транзакция для block/deposit/posting/order/audit/cursor.
- Ограниченные DB-роли и routines, checksum миграций, fail-closed/HALTED, reconciliation, backup/restore.
- Локальный интерфейс на одном экране; приложение не хранит ключи и не подписывает/не отправляет транзакции.

Подробные решения и альтернативы: `FINAL_SPEC.md`, `RESEARCH.md`. Полная трассировка бизнес-, security- и финансовых инвариантов: `TRACEABILITY.md`.

## Сверка с исходным заданием

| Требование варианта 3 | Состояние |
|---|---|
| Sepolia и только нативный тестовый ETH | Реализовано; chain ID закреплён |
| Собственный пассивный адрес получателя | Поддержан через `LEDGER_RECEIVER`; нужен адрес владельца |
| Автоматическое обнаружение без передачи hash | Реализовано и проверено на RPC/фикстурах |
| Поручение `0.01 ETH` → клиентский счёт | Реализовано; synthetic E2E PASS, реальный перевод ожидается |
| После закрытия `0.02 ETH` → нераспознанные | Реализовано; synthetic E2E PASS, реальный перевод ожидается |
| Повторное чтение без двойного зачисления | Проверено на DB/E2E/replay |
| Failed tx и чужой адрес не зачисляются | Проверено на synthetic E2E |
| Один экран, адрес, поручение, депозиты и остатки | Проверено browser E2E |
| Два настоящих Sepolia-перевода и provenance | Не выполнено — требуется внешний Sender и ручная отправка владельцем |

В протоколе `docs/VERIFICATION.md` зафиксирована матрица **41 PASS / 1 PARTIAL / 3 BLOCKED** по T01–T45. Единственный PARTIAL — T39: независимая внешняя экспертиза и production controls не подтверждены. BLOCKED — T40–T42: реальные `0.01` и `0.02 ETH`, provenance и повторная сверка после реальных переводов.

## Проверки, выполненные на коде

- `make check` — PASS, exit 0: format/module/vet, unit, race, fuzz, PostgreSQL integration, pipeline E2E, backup/restore, Staticcheck, Gosec, Gitleaks, Govulncheck, Trivy, Docker build и SBOM.
- `make test-browser` — PASS, exit 0: изолированный Compose, READY, browser activation, restart, XSS-safe rendering, exact Wei, pagination, stale-heartbeat gate, ноль console errors/warnings и независимая reconciliation.
- `LEDGER_AUDIT_SOAK_SECONDS=180 make test-soak` — PASS, exit 0: 180 synthetic blocks / 1 440 deposits, шесть outage/recovery циклов, bounded heap/goroutines/DB pools.
- PostgreSQL fault injection, конкурентное применение блоков, replay, migration checksum, backend termination during observed COMMIT, backup/restore и migrations 001–010 — PASS согласно `docs/VERIFICATION.md`.

Это проверяемые локальные результаты, но не доказательство отсутствия неизвестных уязвимостей, не независимый аудит и не production SLA. Детали и остаточные риски перечислены в `docs/VERIFICATION.md` и `FINAL_SPEC.md`.

## Что не входит в гарантию

Нет mainnet, ERC-20, internal transfers, traces, учёта газа/выводов, автоматического reorg rollback, custody, MPC/HSM, KYC, удалённой многопользовательской IAM или независимой consensus/light-client проверки. Два RPC образуют доверительную модель, а не криптографическое доказательство консенсуса. Сопоставление адреса и суммы — только учебное правило, не идентификация плательщика. Никакая сертификация или production readiness не заявляется.

## Следующий этап

1. Получить публичный адрес отдельного пассивного Receiver.
2. Создать отдельный Sender и получить Sepolia ETH через faucet.
3. Выполнить два перевода вручную в MetaMask: сначала `0.01 ETH` после активации поручения, затем `0.02 ETH` без нового поручения.
4. Сохранить hashes/blocks/receipts, выполнить `make verify-chain`, `make reconcile`, restart и сверить неизменность остатков.
5. Организовать независимый security review и отдельно оценить production controls, если это потребуется вне учебного задания.

Пошаговый сценарий и актуальные faucet-условия: `docs/SEPOLIA_DEMO.md`.
