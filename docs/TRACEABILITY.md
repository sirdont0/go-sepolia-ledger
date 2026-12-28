# Трассировка требований R/S/I → реализация → проверки

Область: учебный Sepolia Ledger v1.0, только третье задание. Источник идентификаторов — [FINAL_SPEC.md](../FINAL_SPEC.md), §§1, 4.3, 8.1. Цифровые критерии T01–T45, статусы и фактические результаты находятся в [VERIFICATION.md](VERIFICATION.md). Матрица ниже фиксирует покрытие и ограничения, а не утверждает, что все проверки прошли или что продукт сертифицирован. Ссылки на код относятся к текущему локальному дереву. [Живой прогон](SEPOLIA_LIVE_RESULTS.md) подтвердил оба перевода, replay и рестарт. Полная повторная сверка диапазона остановилась на временной недоступности RPC.

## R — бизнес-требования

| ID | Реализация / контракт | Критерии и граница доказательства |
|---|---|---|
| R01 | `internal/config/config.go`, `internal/domain/address.go`, `internal/chain/verify.go` (identity), 001 scanner_state | T02, T16, T20, T27; сеть и пассивный адрес неизменяемы для журнала. |
| R02 | `internal/httpapi/server.go` (handleActivateOrder), `internal/chain/verify.go` LatestHeader, 001 orders_one_active_idx, 005 activate_order | T07, T12, T28–T30, T32, T43; ровно 10^16 Wei, один active, activation anchor согласован обоими RPC на выбранной высоте. |
| R03 | 005 apply_block, `internal/audit/pipeline_test.go`, `recovery_test.go` | T07, T10–T13, T34, T40; зачисление подтверждено на фикстурах и на Sepolia. |
| R04 | 005 apply_block (NO_ACTIVE_ORDER), `recovery_test.go` | T07, T10–T11, T34, T41; зачисление подтверждено на фикстурах и на Sepolia. |
| R05 | 005 apply_block/activate_order, unique keys 001, scanner restart/replay | T08–T09, T12–T15, T25–T27, T34; post-COMMIT ACK loss моделируется harness, termination COMMIT проверен на БД. |
| R06 | `internal/chain/verify.go`: discoverCandidates/successfulCandidates/validateBlockReceipts/ensureReceiverHasNoCode | T17–T20; top-level only, ERC-20/internal transfers вне scope. |
| R07 | 005 apply_block, 006–007 read_deposit_page, `internal/httpapi/web/app.js` | T17–T19, T28, T31–T32, T42; explorer фиксирован, хеш не принимается от API-клиента. |
| R08 | `internal/httpapi/web/`, read_snapshot, read_deposit_page | T03, T15, T31–T32; история поручений ограничена последними 50, депозитная keyset pagination. |
| R09 | scanner.initializeOrVerify/Run, 005 apply_block, 009–010 extended reconciliation, API methods | T08, T24–T28, T34, T42, T44–T45; оба реальных депозита сохранены после рестарта. |
| R10 | [README.md](../README.md) (внешний кошелёк), сервис не отправляет ETH | Два перевода выполнены внешним тестовым кошельком. |
| R11 | README, FINAL_SPEC, RESEARCH, VERIFICATION, Makefile, scripts, эта матрица | T37–T39; проект опубликован в приватном репозитории, независимое регуляторное заключение отсутствует. |
| R12 | `internal/scanner/service.go`, 005 apply_block, 001 latch_integrity_failure | T09, T19, T21, T23–T27, T33, T36; недоступность halt persistence отражается ошибкой, DBA/катастрофический консенсус вне гарантий. |

## S — безопасность

| ID | Реализация / контроль | Проверки / остаточный риск |
|---|---|---|
| S01 | chain.CheckIdentity, pinned Sepolia genesis, config receiver | T02, T16, T27; два RPC — доверительная, не consensus-proof модель. |
| S02 | chain.FinalizedRange/AgreeHeader/LatestHeader | T22–T24, T43; latest activation anchor также требует совпадения numbered header на обоих RPC; сговор/общая инфраструктура RPC не исключены. |
| S03 | scanner parent/cursor continuity, 005 apply_block/reconcile | T09, T24–T27, T33; finalized conflict — halt, автоматического rewind нет. |
| S04 | chain.validateBlockTransactions/validateBlockReceipts | T17–T19, T22; roots привязаны к согласованному header. |
| S05 | chain.discoverCandidates/successfulCandidates | T18–T20; точная модель direct top-level transfer, не полный баланс адреса. |
| S06 | 001 roles/ACL, migrator owner, scripts/01-create-roles.sh, restricted routines | T06, T28, T37; скомпрометированный scanner/owner/DBA вне доверительной границы. |
| S07 | 001 unique+FK, 005 apply_block/activate_order, lock/transaction | T08–T15, T25–T27; аппаратная потеря volume и multi-node failover не проверены. |
| S08 | 005 reconcile, scanner startup/periodic reconciliation, ledgerctl verify-chain | T09, T24, T33–T34, T36, T42; CLI read-only по поведению, использует scanner credential, не защищает от злонамеренного DBA. |
| S09 | 005 activate_order (idempotency, freshness, status), apply_block order match | T07–T12, T14, T30; сумма/адрес не являются идентификацией клиента. |
| S10 | server hostGuard/validOrigin/CSRF/CrossOriginProtection | T28–T29, T31; локальный доверенный OS/user, не удалённая IAM. |
| S11 | server securityHeaders, web/app.js textContent + fixed explorer | T28–T32; UI fixtures не доказывают inclusion в реальной сети. |
| S12 | config RPC allowlist, chain DialEndpoint (TLS, redirect, limit), safeError | T02, T16, T21, T35; доверие к CA и DNS/хосту сохраняется. |
| S13 | PostgreSQL typed binds, definer search_path/owner, ACL, migration checksum | T04–T06, T13, T37; migration/owner credential — privileged trust boundary. |
| S14 | HTTP timeouts/rate limits, bounded body/RPC response/DB pool, scanner retry/degrade | T21, T23–T25, T28, T36; fixture soak ограничен по времени, Prometheus отдаёт базовые метрики ready/cursor/deposits, полный набор §8.4 и алертинг не подтверждены. |
| S15 | Dockerfile pinned digests/nonroot, compose limits, go.mod/sum, scripts/security.sh, SBOM | T37–T38; нет attested release, защищённой CI/branch, проверки подписей всех upstream или заявленной byte-identical reproducibility; scan не гарантирует отсутствие zero-days. |
| S16 | scripts/backup.sh/restore-test.sh (SHA-256 sidecar), PostgreSQL durability, recovery harness | T25, T27, T34; checksum обнаруживает случайную порчу, не аутентифицирует источник, DBA/volume loss и реальный recovery RTO/RPO вне доказательства. |
| S17 | 001 audit_events, 005/008 core reconciliation, 009–010 initialization/activation audit reconciliation, slog/error redaction | T13, T27, T33, T35, T45; не централизованный tamper-proof журнал; полнота полей и алертинг production не заявлены. |
| S18 | API accepts only empty activation object, no wallet/sign/send API; external wallet documented | T20, T28, T35, T38, T40–T42; отсутствие реальных ключей в сервисе, синтетические test-only signatures. |

## I — финансовые и транзакционные инварианты

| ID | Enforcement | Критерии |
|---|---|---|
| I01 | 001 unique(chain_id,tx_hash), 005 immutable replay comparison | T05, T08–T09, T12 |
| I02 | 001 unique(block_number,tx_index), chain_id fixed by CHECK | T05, T09, T12 |
| I03 | 001 postings PK/FK, 005 apply_block inserts pair atomically, reconcile completeness | T05, T13, T27, T33; arbitrary DBA DML не предотвращается, но нарушение проверяется. |
| I04 | 001 wei_positive and account CHECKs, single amount through deposit FK | T01, T05, T07, T13 |
| I05 | 005 reconcile, 006 read_snapshot, exact integer arithmetic | T03, T07, T15, T33–T34, T36 |
| I06 | No runtime UPDATE/DELETE on journal, positive accepted amounts, atomic append | T06–T09, T12–T15, T34 |
| I07 | 001 orders_one_active_idx, 005 activation/state lock | T07, T12, T30 |
| I08 | 001 unique(order_id) + shape/FK, 005 atomic closure/reconcile | T05, T07, T11–T13, T33 |
| I09 | 005 apply_block checks exact amount/address/height, reconcile orderMatchMismatches | T07, T10–T13, T33–T34 |
| I10 | 001 credit/account/order/reason CHECKs, 005 unrecognizedShapeMismatches | T05, T07, T10–T11, T33 |
| I11 | 001 cursor CHECK, 005 expected cursor/parent lock and reconcile chain prefix | T09, T13–T15, T24–T27, T33–T34 |
| I12 | 001 composite FK(block_number,block_hash) and fixed chain, 005 cursor checks | T05, T09, T13, T24–T27, T33 |
| I13 | 005 canonical replay and activation idempotency, 003 read_block | T08–T09, T12, T14, T26 |
| I14 | PostgreSQL atomic transaction/snapshot, 005 cursor CAS | T12–T15, T25–T27, T34 |
| I15 | 005 apply_block HALTED guard, 001 latch/ACL, 009–010 activation-anchor/initialization audit invariants, scanner startup check | T06, T24, T26, T33, T45 |

## Ограничения независимой проверки

Исходный код выделен в самостоятельный private GitHub repository `sirdont0/sepolia-ledger`; локальные security-отчёты и SHA-256 manifest из `.tools/reports/audit-tree.sha256` остаются в игнорируемом `.tools/` и не публикуются как исходники. Для повторной проверки используйте команды из README и сверяйте их результаты с `VERIFICATION.md`. Внешняя экспертиза и сертификация не заменяются self-review или агентным review; независимый read-only review и закрытие найденных дефектов фиксируются отдельно в `VERIFICATION.md`.
