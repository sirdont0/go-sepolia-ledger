# Go Sepolia Ledger

[![CI](https://github.com/sirdont0/go-sepolia-ledger/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/sirdont0/go-sepolia-ledger/actions/workflows/ci.yml)

Учебный Go-сервис, который самостоятельно обнаруживает успешные входящие переводы нативного ETH в Ethereum Sepolia и отражает их в двух учётных счетах. Проект реализует только вариант 3 исходного тестового задания.

> **Статус:** учебный MVP. Два обязательных перевода выполнены в Sepolia. Это не production custody-система, не криптодепозитарий и не сертифицированное средство защиты.

## Обзор модуля

| Раздел | Как начать |
| --- | --- |
| Запуск | `make setup RECEIVER=0x…`, затем `make run` |
| Проверка | `make verify` без live-переводов и RPC-ключей |
| Документация | [Спецификация](FINAL_SPEC.md) · [Указатель](docs/README.md) |

**Модули:** [Go Authorization](https://github.com/sirdont0/go-authorization) · [Go MPC Signing](https://github.com/sirdont0/go-mpc-signing) · Go Sepolia Ledger

## Результат задания

| Сценарий | Фактический результат |
|---|---|
| `0.01 ETH` при активном поручении | Поручение закрыто, сумма зачислена на клиентский счёт — блок `12427349` |
| `0.02 ETH` после закрытия поручения | Зачислено в нераспознанные поступления; клиентский остаток не изменился — блок `12427435` |
| `1 Wei` на другой адрес | Депозит не создан — блок `12427351` |
| Replay и restart | Повторное применение блоков не создало новых проводок; после рестарта состояние и остатки сохранились |

Транзакции, receipts, адреса и результаты сверки: [доказательства live-прогона](docs/SEPOLIA_LIVE_RESULTS.md). Полная матрица из 45 проверок: [VERIFICATION.md](docs/VERIFICATION.md).

## Быстрый запуск

**Требования:** Docker с Compose v2, Go 1.27.5, Make, Bash, OpenSSL, Python 3 и доступ к двум публичным Sepolia RPC.

1. Создай отдельный пассивный тестовый адрес-получатель во внешнем кошельке. Он не должен отправлять транзакции, иметь bytecode или подписывать EIP-7702 authorizations.
2. Из каталога репозитория выполни:

   ```sh
   make setup RECEIVER=0xВАШ_ПУБЛИЧНЫЙ_АДРЕС
   make run
   ```

3. Открой `http://127.0.0.1:8080` и дождись состояния `READY`.

`make setup` создаёт локальный `.env` с отдельными случайными паролями БД и ограниченными правами доступа. Повторный запуск не перезаписывает существующий файл. `make run` собирает контейнеры, запускает PostgreSQL, применяет миграции, фиксирует начальный finalized anchor и запускает сервис.

Остановка без удаления данных: `make stop`. Удаление контейнеров и сети без удаления named volume: `make down`. Не используй `docker compose down -v` для стенда с нужными данными.

## Автоматические проверки

Основная команда из задания:

```sh
make check
```

Она проверяет форматирование, модули, `go vet`, unit/race/fuzz tests, PostgreSQL integration и fault injection, synthetic RPC → scanner → PostgreSQL → HTTP E2E, backup/restore, операторские команды, Staticcheck, Gosec, Gitleaks, Govulncheck (source и оба бинарника), Trivy (filesystem и image), Docker build и CycloneDX SBOM. Security-инструменты закреплены по версиям и устанавливаются в `.tools/bin`; отчёты сохраняются локально в `.tools/reports/`.

Дополнительные прогоны:

| Команда | Что проверяет |
|---|---|
| `make test-local` | Детерминированные Go, race, fuzz, PostgreSQL и recovery checks без загрузки security-инструментов |
| `make test-audit` | Synthetic E2E и backfill: по умолчанию 1 000 блоков / 8 000 депозитов |
| `LEDGER_AUDIT_STRESS_BLOCKS=2000 make test-audit` | Расширенный backfill: 2 000 блоков / 16 000 депозитов |
| `LEDGER_AUDIT_SOAK_SECONDS=180 make test-soak` | 180-секундный synthetic steady-state с RPC outage/recovery и метриками памяти/пула |
| `make test-recovery` | Реальный `pg_dump`/`pg_restore` и продолжение scanner от сохранённого cursor |
| `make test-operator-backup` | Команды backup/restore, checksum sidecar и негативные сценарии |
| `make test-browser` | Изолированный Compose + Playwright; UI/restart/pagination/security fixtures, без отправки ETH. Зависит от публичных RPC; последний повтор после live-demo остановился до UI-тестов из-за недоступности RPC-A, предыдущий полный прогон прошёл. |

Live RPC и операторские команды:

```sh
make rpc-smoke
make verify-chain
make reconcile
make backup
make restore-test BACKUP=backups/имя.dump
```

`make test-audit`, `make test-soak` и `make test-browser` используют фикстуры или изолированный временный стенд. Они не отправляют реальные ETH. `make test-browser` требует Node.js/npm, Playwright browser и свободный локальный порт 8080. Недоступность публичного RPC может остановить live RPC/browser checks.

## Архитектура

```mermaid
flowchart TD
    A[PublicNode RPC] --> C[Проверка chain identity и headers]
    B[Tenderly Sepolia RPC] --> C
    C --> D[Последовательный finalized scanner]
    D --> E[Проверка transaction и receipt roots]
    E --> F[PostgreSQL: атомарный apply_block]
    F --> G[Deposits, postings, order, audit, cursor]
    G --> H[Локальный HTTP API]
    H --> I[Один экран]
```

### Основные решения

- **Два RPC и finalized polling.** Сервис сканирует последовательные высоты, сверяет chain identity и headers, локально проверяет transaction/receipt roots. Это позволяет восстановиться от durable cursor и не зависит от пользовательского transaction hash.
- **PostgreSQL вместо in-memory журнала.** Block evidence, депозиты, проводки, поручение, audit и cursor фиксируются одной транзакцией. Replay идемпотентен, состояние переживает рестарт.
- **Точные суммы.** ETH хранится и рассчитывается в целых Wei/`numeric`; `float` не используется.
- **Double-entry ledger.** На депозит создаются сбалансированные записи; reconciliation проверяет полноту и связи между депозитами, проводками и блоками.
- **Least privilege и fail-closed.** DB-роли разделены по назначению; миграции имеют checksum; доказанное нарушение целостности переводит сервис в durable `HALTED`, временная недоступность — в `DEGRADED`.
- **Локальный интерфейс.** HTTP привязан к loopback; используются Host/Origin/CSRF checks, CSP, no-store и безопасное отображение недоверенных данных.

## Карта репозитория

| Документ | Содержание |
|---|---|
| [`SPEC.md`](SPEC.md) | Границы и требования варианта 3 |
| [`FINAL_SPEC.md`](FINAL_SPEC.md) | Финальная архитектура, security requirements и Definition of Done |
| [`RESEARCH.md`](RESEARCH.md) | Исследование RPC, способов обнаружения и альтернатив |
| [`docs/IMPLEMENTATION_JOURNAL.md`](docs/IMPLEMENTATION_JOURNAL.md) | Этапы реализации: цели, ограничения, выборы и проверки |
| [`docs/FINAL_REPORT.md`](docs/FINAL_REPORT.md) | Сверка результата с исходным заданием |
| [`docs/VERIFICATION.md`](docs/VERIFICATION.md) | Матрица T01–T45, команды, результаты и остаточные ограничения |
| [`docs/TRACEABILITY.md`](docs/TRACEABILITY.md) | Трассировка бизнес-, security- и финансовых инвариантов R/S/I |
| [`docs/SEPOLIA_DEMO.md`](docs/SEPOLIA_DEMO.md) | Пошаговый runbook для повторения двух переводов |
| [`docs/SEPOLIA_LIVE_RESULTS.md`](docs/SEPOLIA_LIVE_RESULTS.md) | Реальные транзакции, блоки, replay, restart и reconciliation |
| [`docs/AI_USAGE.md`](docs/AI_USAGE.md) | Прозрачное описание использования ИИ и review |

## Границы и безопасность

Сервис не принимает seed phrase/private key, не подписывает и не отправляет транзакции. `.env`, локальные security reports, SBOM и backup dumps исключены из Git. Перед использованием проверь `.gitignore` и не публикуй секреты.

Вне MVP: Ethereum Mainnet, ERC-20, internal transfers/traces, gas accounting, withdrawals, автоматический reorg rollback, custody/MPC/HSM, KYC, удалённая многопользовательская IAM и независимая consensus/light-client verification. Два RPC — доверительная модель, а сопоставление по адресу и сумме — только учебное правило, не идентификация плательщика.

## Использование ИИ

ИИ помогал с исследованием, проектированием, реализацией, тестами и документацией; владелец задавал требования и ограничения, принимал решения и контролировал реальные действия внешнего кошелька. Детали, включая один read-only review и конкретный пример исправленного результата ИИ, описаны в [`docs/AI_USAGE.md`](docs/AI_USAGE.md). Логи чатов и промпты для сдачи не требуются.
