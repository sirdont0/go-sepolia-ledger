-- Harden scanner halt serialization, deterministic classification, and audit reconciliation.
-- Previous migrations remain immutable.

CREATE OR REPLACE FUNCTION ledger.apply_block(
    p_expected_number bigint,
    p_expected_hash bytea,
    p_block_number bigint,
    p_block_hash bytea,
    p_parent_hash bytea,
    p_transactions_root bytea,
    p_receipts_root bytea,
    p_block_timestamp bigint,
    p_transaction_count integer,
    p_receipts_verified boolean,
    p_candidates jsonb
) RETURNS text
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
DECLARE
    v_state ledger.scanner_state%ROWTYPE;
    v_existing ledger.blocks%ROWTYPE;
    v_item jsonb;
    v_tx_hash bytea;
    v_block_hash bytea;
    v_from bytea;
    v_to bytea;
    v_amount numeric;
    v_tx_index integer;
    v_receipt_status smallint;
    v_order_id uuid;
    v_deposit_id bigint;
    v_account text;
    v_reason text;
    v_error text;
    v_sqlstate text;
BEGIN
    -- Acquire the singleton lock outside the exception subtransaction. If a
    -- later integrity exception rolls back block mutations, this lock remains
    -- held until HALTED and its audit event are committed.
    SELECT * INTO v_state FROM ledger.scanner_state WHERE singleton FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'not_initialized';
    END IF;
    IF v_state.status = 'HALTED' THEN
        RETURN 'halted';
    END IF;
    BEGIN
        IF p_expected_number IS NULL OR p_expected_number < 0 OR p_expected_hash IS NULL OR octet_length(p_expected_hash) <> 32
           OR p_block_number IS NULL OR p_block_number < 0 OR p_block_hash IS NULL OR octet_length(p_block_hash) <> 32
           OR p_parent_hash IS NULL OR octet_length(p_parent_hash) <> 32
           OR p_transactions_root IS NULL OR octet_length(p_transactions_root) <> 32
           OR p_receipts_root IS NULL OR octet_length(p_receipts_root) <> 32
           OR p_block_timestamp IS NULL OR p_block_timestamp < 0
           OR p_transaction_count IS NULL OR p_transaction_count < 0
           OR p_receipts_verified IS DISTINCT FROM true
           OR p_candidates IS NULL OR jsonb_typeof(p_candidates) <> 'array' THEN
            RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'invalid_verified_block_payload';
        END IF;

        -- Validate canonical JSON before any casts or replay comparisons. SQL
        -- NULL/three-valued logic must not allow absent evidence fields.
        IF jsonb_array_length(p_candidates) > p_transaction_count OR EXISTS (
            SELECT 1 FROM jsonb_array_elements(p_candidates) AS item(value)
            WHERE jsonb_typeof(value) IS DISTINCT FROM 'object'
               OR jsonb_typeof(value -> 'txHash') IS DISTINCT FROM 'string'
               OR jsonb_typeof(value -> 'blockHash') IS DISTINCT FROM 'string'
               OR jsonb_typeof(value -> 'from') IS DISTINCT FROM 'string'
               OR jsonb_typeof(value -> 'to') IS DISTINCT FROM 'string'
               OR jsonb_typeof(value -> 'amountWei') IS DISTINCT FROM 'string'
               OR jsonb_typeof(value -> 'txIndex') IS DISTINCT FROM 'number'
               OR jsonb_typeof(value -> 'receiptStatus') IS DISTINCT FROM 'number'
               OR (value ->> 'txHash') !~ '^0x[0-9a-fA-F]{64}$'
               OR (value ->> 'blockHash') !~ '^0x[0-9a-fA-F]{64}$'
               OR (value ->> 'from') !~ '^0x[0-9a-fA-F]{40}$'
               OR (value ->> 'to') !~ '^0x[0-9a-fA-F]{40}$'
               OR (value ->> 'amountWei') !~ '^[1-9][0-9]{0,77}$'
               OR (value ->> 'txIndex') !~ '^(0|[1-9][0-9]{0,9})$'
               OR (value ->> 'receiptStatus') IS DISTINCT FROM '1'
               OR (value - ARRAY['txHash','blockHash','from','to','amountWei','txIndex','receiptStatus']) <> '{}'::jsonb
        ) THEN
            RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'invalid_deposit_candidate';
        END IF;

        IF p_block_number <= v_state.cursor_number THEN
            SELECT * INTO v_existing FROM ledger.blocks WHERE block_number = p_block_number;
            IF FOUND AND v_existing.block_hash = p_block_hash AND v_existing.parent_hash = p_parent_hash
               AND v_existing.transactions_root = p_transactions_root AND v_existing.receipts_root = p_receipts_root
               AND v_existing.block_timestamp = p_block_timestamp
               AND v_existing.transaction_count = p_transaction_count
               AND v_existing.receipts_verified = p_receipts_verified
               AND (SELECT count(*) FROM ledger.deposits d WHERE d.block_number = p_block_number) = jsonb_array_length(p_candidates)
               AND (SELECT count(DISTINCT (candidate.value ->> 'txIndex')::integer)
                    FROM jsonb_array_elements(p_candidates) AS candidate(value)) = jsonb_array_length(p_candidates)
               AND NOT EXISTS (
                    SELECT 1
                    FROM jsonb_array_elements(p_candidates) AS candidate(value)
                    WHERE NOT EXISTS (
                        SELECT 1 FROM ledger.deposits d
                        WHERE d.chain_id = v_state.chain_id
                          AND d.tx_hash = decode(substr(candidate.value ->> 'txHash', 3), 'hex')
                          AND d.block_number = p_block_number
                          AND d.block_hash = p_block_hash
                          AND d.block_hash = decode(substr(candidate.value ->> 'blockHash', 3), 'hex')
                          AND d.tx_index = (candidate.value ->> 'txIndex')::integer
                          AND d.from_address = decode(substr(candidate.value ->> 'from', 3), 'hex')
                          AND d.to_address = decode(substr(candidate.value ->> 'to', 3), 'hex')
                          AND d.amount_wei = (candidate.value ->> 'amountWei')::numeric
                          AND d.receipt_status = (candidate.value ->> 'receiptStatus')::smallint
                    )
               ) THEN
                RETURN 'replay';
            END IF;
            RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'conflicting_replayed_block';
        END IF;
        IF p_expected_number IS DISTINCT FROM v_state.cursor_number OR p_expected_hash IS DISTINCT FROM v_state.cursor_hash THEN
            RETURN 'stale';
        END IF;
        IF p_block_number <> v_state.cursor_number + 1 OR p_parent_hash <> v_state.cursor_hash THEN
            RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'block_continuity_violation';
        END IF;

        INSERT INTO ledger.blocks(block_number, block_hash, parent_hash, transactions_root, receipts_root,
                                  block_timestamp, transaction_count, receipts_verified)
        VALUES (p_block_number, p_block_hash, p_parent_hash, p_transactions_root, p_receipts_root,
                p_block_timestamp, p_transaction_count, p_receipts_verified);

        FOR v_item IN
            SELECT value FROM jsonb_array_elements(p_candidates)
            ORDER BY (value ->> 'txIndex')::integer
        LOOP
            v_tx_hash := decode(substr(v_item ->> 'txHash', 3), 'hex');
            v_block_hash := decode(substr(v_item ->> 'blockHash', 3), 'hex');
            v_from := decode(substr(v_item ->> 'from', 3), 'hex');
            v_to := decode(substr(v_item ->> 'to', 3), 'hex');
            v_amount := (v_item ->> 'amountWei')::numeric;
            v_tx_index := (v_item ->> 'txIndex')::integer;
            v_receipt_status := (v_item ->> 'receiptStatus')::smallint;
            IF octet_length(v_tx_hash) <> 32 OR octet_length(v_block_hash) <> 32
               OR octet_length(v_from) <> 20 OR octet_length(v_to) <> 20
               OR v_block_hash <> p_block_hash OR v_to <> v_state.recipient OR v_from = v_state.recipient
               OR v_amount <= 0 OR v_amount > 115792089237316195423570985008687907853269984665640564039457584007913129639935
               OR v_amount <> trunc(v_amount) OR v_tx_index < 0 OR v_tx_index >= p_transaction_count
               OR v_receipt_status <> 1 THEN
                RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'invalid_deposit_candidate';
            END IF;

            v_order_id := NULL;
            v_account := 'LIABILITY_UNRECOGNIZED';
            v_reason := 'NO_ACTIVE_ORDER';
            SELECT id INTO v_order_id
            FROM ledger.orders
            WHERE state = 'ACTIVE' AND recipient = v_to AND amount_wei = v_amount
              AND p_block_number > activation_height
            FOR UPDATE;
            IF FOUND THEN
                v_account := 'LIABILITY_CLIENT';
                v_reason := NULL;
            ELSE
                IF EXISTS (SELECT 1 FROM ledger.orders WHERE state = 'ACTIVE' AND p_block_number <= activation_height) THEN
                    v_reason := 'BEFORE_ACTIVATION';
                ELSIF EXISTS (SELECT 1 FROM ledger.orders WHERE state = 'ACTIVE') THEN
                    v_reason := 'AMOUNT_MISMATCH';
                END IF;
            END IF;

            INSERT INTO ledger.deposits(chain_id, tx_hash, block_number, block_hash, tx_index, from_address,
                                        to_address, amount_wei, receipt_status, credit_account, reason, order_id)
            VALUES (v_state.chain_id, v_tx_hash, p_block_number, p_block_hash, v_tx_index, v_from,
                    v_to, v_amount, v_receipt_status, v_account, v_reason, v_order_id)
            RETURNING id INTO v_deposit_id;

            INSERT INTO ledger.postings(deposit_id, debit_account, credit_account)
            VALUES (v_deposit_id, 'ASSET_SEPOLIA_ETH', v_account);

            IF v_order_id IS NOT NULL THEN
                UPDATE ledger.orders SET state = 'CLOSED', closed_at = clock_timestamp()
                WHERE id = v_order_id AND state = 'ACTIVE';
                IF NOT FOUND THEN
                    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'order_closure_race';
                END IF;
                INSERT INTO ledger.audit_events(event_type, object_id, block_number, tx_hash, metadata)
                VALUES ('ORDER_CLOSED', v_order_id::text, p_block_number, v_tx_hash,
                        jsonb_build_object('depositId', v_deposit_id::text, 'amountWei', v_amount::text,
                                           'recipient', '0x' || encode(v_to, 'hex')));
            END IF;
            INSERT INTO ledger.audit_events(event_type, object_id, block_number, tx_hash, metadata)
            VALUES ('DEPOSIT_POSTED', v_deposit_id::text, p_block_number, v_tx_hash,
                    jsonb_build_object('creditAccount', v_account, 'amountWei', v_amount::text, 'reason', v_reason));
        END LOOP;

        UPDATE ledger.scanner_state SET cursor_number = p_block_number, cursor_hash = p_block_hash,
               status = v_state.status, integrity_error = NULL, updated_at = clock_timestamp()
        WHERE singleton;
        INSERT INTO ledger.audit_events(event_type, object_id, block_number, metadata)
        VALUES ('BLOCK_APPLIED', encode(p_block_hash, 'hex'), p_block_number,
                jsonb_build_object('transactionCount', p_transaction_count, 'candidateCount', jsonb_array_length(p_candidates),
                                   'receiptsVerified', p_receipts_verified));
        RETURN 'applied';
    EXCEPTION WHEN OTHERS THEN
        GET STACKED DIAGNOSTICS v_error = MESSAGE_TEXT, v_sqlstate = RETURNED_SQLSTATE;
        IF left(v_sqlstate, 2) NOT IN ('22', '23') AND v_sqlstate <> 'P0001' THEN
            RAISE;
        END IF;
        IF v_error NOT IN ('invalid_verified_block_payload', 'conflicting_replayed_block', 'block_continuity_violation',
                           'invalid_deposit_candidate', 'order_closure_race') THEN
            v_error := 'database_integrity_constraint';
        END IF;
        UPDATE ledger.scanner_state SET status = 'HALTED', integrity_error = left(v_error, 500), updated_at = clock_timestamp()
        WHERE singleton;
        INSERT INTO ledger.audit_events(event_type, object_id, block_number, metadata)
        VALUES ('INTEGRITY_HALTED', 'scanner_state', p_block_number,
                jsonb_build_object('reason', left(v_error, 500), 'sqlstate', v_sqlstate));
        RETURN 'halted';
    END;
END
$function$;


CREATE OR REPLACE FUNCTION ledger.reconcile() RETURNS jsonb
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
    SELECT jsonb_build_object(
        'depositCount', (SELECT count(*) FROM ledger.deposits),
        'postingCount', (SELECT count(*) FROM ledger.postings),
        'missingPostings', (SELECT count(*) FROM ledger.deposits d LEFT JOIN ledger.postings p ON p.deposit_id = d.id WHERE p.deposit_id IS NULL),
        'orphanPostings', (SELECT count(*) FROM ledger.postings p LEFT JOIN ledger.deposits d ON d.id = p.deposit_id WHERE d.id IS NULL),
        'clientWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.credit_account = 'LIABILITY_CLIENT'), '0'),
        'unrecognizedWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.credit_account = 'LIABILITY_UNRECOGNIZED'), '0'),
        'assetWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.debit_account = 'ASSET_SEPOLIA_ETH'), '0'),
        'depositWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.deposits d), '0'),
        'cursorBlockMatches', coalesce((SELECT CASE WHEN s.cursor_number = s.anchor_number THEN s.cursor_hash = s.anchor_hash ELSE EXISTS (
            SELECT 1 FROM ledger.blocks b WHERE b.block_number = s.cursor_number AND b.block_hash = s.cursor_hash
        ) END FROM ledger.scanner_state s WHERE s.singleton), false),
        'blockCountMatches', coalesce((SELECT
            (SELECT count(*) FROM ledger.blocks b WHERE b.block_number > s.anchor_number AND b.block_number <= s.cursor_number) = (s.cursor_number - s.anchor_number)
            AND NOT EXISTS (SELECT 1 FROM ledger.blocks b WHERE b.block_number <= s.anchor_number OR b.block_number > s.cursor_number)
            FROM ledger.scanner_state s WHERE s.singleton), false),
        'brokenBlockLinks', (SELECT count(*) FROM ledger.blocks b CROSS JOIN ledger.scanner_state s
            WHERE b.block_number > s.anchor_number AND b.block_number <= s.cursor_number
              AND ((b.block_number - 1 = s.anchor_number AND b.parent_hash <> s.anchor_hash)
                OR (b.block_number - 1 > s.anchor_number AND NOT EXISTS (
                    SELECT 1 FROM ledger.blocks previous
                    WHERE previous.block_number = b.block_number - 1 AND previous.block_hash = b.parent_hash
                )))),
        'unverifiedBlocks', (SELECT count(*) FROM ledger.blocks b WHERE NOT b.receipts_verified),
        'depositsBeyondCursor', (SELECT count(*) FROM ledger.deposits d CROSS JOIN ledger.scanner_state s WHERE d.block_number > s.cursor_number),
        'depositBlockMismatches', (SELECT count(*) FROM ledger.deposits d LEFT JOIN ledger.blocks b
            ON b.block_number = d.block_number AND b.block_hash = d.block_hash
            CROSS JOIN ledger.scanner_state s
            WHERE b.block_number IS NULL OR d.tx_index >= b.transaction_count OR d.tx_index < 0
               OR d.chain_id <> s.chain_id OR d.to_address <> s.recipient OR d.from_address = s.recipient
               OR d.receipt_status <> 1),
        'identityMismatches', (SELECT count(*) FROM ledger.scanner_state s
            WHERE s.chain_id <> 11155111 OR s.genesis_hash <> decode('25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9', 'hex')),
        'auditCoverageMismatches', (
            (SELECT count(*) FROM ledger.blocks b WHERE (SELECT count(*) FROM ledger.audit_events a
                WHERE a.event_type = 'BLOCK_APPLIED' AND a.block_number = b.block_number
                  AND a.object_id = encode(b.block_hash, 'hex')) <> 1)
            + (SELECT count(*) FROM ledger.deposits d WHERE (SELECT count(*) FROM ledger.audit_events a
                WHERE a.event_type = 'DEPOSIT_POSTED' AND a.object_id = d.id::text
                  AND a.block_number = d.block_number AND a.tx_hash = d.tx_hash
                  AND a.metadata ->> 'creditAccount' = d.credit_account
                  AND a.metadata ->> 'amountWei' = d.amount_wei::text
                  AND (a.metadata ->> 'reason') IS NOT DISTINCT FROM d.reason) <> 1)
            + (SELECT count(*) FROM ledger.orders o WHERE (SELECT count(*) FROM ledger.audit_events a
                WHERE a.event_type = 'ORDER_ACTIVATED' AND a.object_id = o.id::text
                  AND a.block_number = o.activation_height
                  AND a.metadata ->> 'amountWei' = o.amount_wei::text
                  AND a.metadata ->> 'activationHash' = encode(o.activation_hash, 'hex')
                  AND a.metadata ->> 'activationSource' = o.activation_source
                  AND a.metadata ->> 'providerAHeight' = o.provider_a_height::text
                  AND a.metadata ->> 'providerBHeight' = o.provider_b_height::text) <> 1)
            + (SELECT count(*) FROM ledger.orders o WHERE o.state = 'CLOSED'
                AND (SELECT count(*) FROM ledger.audit_events a
                    JOIN ledger.deposits d ON d.order_id = o.id
                    WHERE a.event_type = 'ORDER_CLOSED' AND a.object_id = o.id::text
                      AND a.block_number = d.block_number AND a.tx_hash = d.tx_hash
                      AND a.metadata ->> 'depositId' = d.id::text
                      AND a.metadata ->> 'amountWei' = d.amount_wei::text
                      AND a.metadata ->> 'recipient' = '0x' || encode(d.to_address, 'hex')) <> 1)
        ),
        'orphanAuditEvents', (SELECT count(*) FROM ledger.audit_events a
            WHERE (a.event_type = 'BLOCK_APPLIED' AND NOT EXISTS (
                    SELECT 1 FROM ledger.blocks b WHERE b.block_number = a.block_number
                      AND a.object_id = encode(b.block_hash, 'hex')))
               OR (a.event_type = 'DEPOSIT_POSTED' AND NOT EXISTS (
                    SELECT 1 FROM ledger.deposits d WHERE d.id::text = a.object_id
                      AND d.block_number = a.block_number AND d.tx_hash = a.tx_hash))
               OR (a.event_type = 'ORDER_ACTIVATED' AND NOT EXISTS (
                    SELECT 1 FROM ledger.orders o WHERE o.id::text = a.object_id
                      AND o.activation_height = a.block_number))
               OR (a.event_type = 'ORDER_CLOSED' AND NOT EXISTS (
                    SELECT 1 FROM ledger.orders o JOIN ledger.deposits d ON d.order_id = o.id
                    WHERE o.id::text = a.object_id AND o.state = 'CLOSED'
                      AND d.id::text = a.metadata ->> 'depositId'
                      AND d.block_number = a.block_number AND d.tx_hash = a.tx_hash))
               OR (a.event_type = 'INTEGRITY_HALTED' AND NOT EXISTS (
                    SELECT 1 FROM ledger.scanner_state s WHERE s.singleton AND s.status = 'HALTED'))),
        'blockEvidenceMismatches', (SELECT count(*) FROM ledger.blocks b
            LEFT JOIN ledger.audit_events a ON a.event_type = 'BLOCK_APPLIED'
                AND a.block_number = b.block_number AND a.object_id = encode(b.block_hash, 'hex')
            WHERE a.id IS NULL
               OR a.metadata ->> 'transactionCount' IS DISTINCT FROM b.transaction_count::text
               OR a.metadata ->> 'candidateCount' IS DISTINCT FROM
                    (SELECT count(*)::text FROM ledger.deposits d WHERE d.block_number = b.block_number)
               OR a.metadata ->> 'receiptsVerified' IS DISTINCT FROM 'true'),
        'closedOrdersWithoutDeposit', (SELECT count(*) FROM ledger.orders o LEFT JOIN ledger.deposits d ON d.order_id = o.id WHERE o.state = 'CLOSED' AND d.id IS NULL),
        'clientDepositsWithoutClosedOrder', (SELECT count(*) FROM ledger.deposits d LEFT JOIN ledger.orders o ON o.id = d.order_id WHERE d.credit_account = 'LIABILITY_CLIENT' AND (o.id IS NULL OR o.state <> 'CLOSED')),
        'orderMatchMismatches', (SELECT count(*) FROM ledger.deposits d LEFT JOIN ledger.orders o ON o.id = d.order_id
            WHERE d.credit_account = 'LIABILITY_CLIENT'
              AND (o.id IS NULL OR o.chain_id <> d.chain_id OR o.recipient <> d.to_address
                   OR o.amount_wei <> d.amount_wei OR d.block_number <= o.activation_height)),
        'postingAccountMismatches', (SELECT count(*) FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id
            WHERE p.debit_account <> 'ASSET_SEPOLIA_ETH' OR p.credit_account <> d.credit_account),
        'unrecognizedShapeMismatches', (SELECT count(*) FROM ledger.deposits d
            WHERE d.credit_account = 'LIABILITY_UNRECOGNIZED'
              AND (d.order_id IS NOT NULL OR d.reason NOT IN ('NO_ACTIVE_ORDER', 'BEFORE_ACTIVATION', 'AMOUNT_MISMATCH'))),
        'reasonClassificationMismatches', (
            WITH posted AS (
                SELECT d.*, a.created_at AS posted_at
                FROM ledger.deposits d
                JOIN ledger.audit_events a ON a.event_type = 'DEPOSIT_POSTED'
                    AND a.object_id = d.id::text AND a.block_number = d.block_number AND a.tx_hash = d.tx_hash
                WHERE d.credit_account = 'LIABILITY_UNRECOGNIZED'
            ), classified AS (
                SELECT p.*, active.id AS active_order_id, active.amount_wei AS active_amount,
                       active.activation_height
                FROM posted p
                LEFT JOIN LATERAL (
                    SELECT o.id, o.amount_wei, o.activation_height
                    FROM ledger.orders o
                    JOIN ledger.audit_events activated ON activated.event_type = 'ORDER_ACTIVATED'
                        AND activated.object_id = o.id::text
                    LEFT JOIN LATERAL (
                        SELECT closed.created_at FROM ledger.audit_events closed
                        WHERE closed.event_type = 'ORDER_CLOSED' AND closed.object_id = o.id::text
                        ORDER BY closed.id LIMIT 1
                    ) closure ON true
                    WHERE activated.created_at < p.posted_at
                      AND (closure.created_at IS NULL OR closure.created_at > p.posted_at)
                    ORDER BY activated.created_at DESC
                    LIMIT 1
                ) active ON true
            )
            SELECT count(*) FROM classified
            WHERE (active_order_id IS NULL AND reason IS DISTINCT FROM 'NO_ACTIVE_ORDER')
               OR (active_order_id IS NOT NULL AND block_number <= activation_height
                   AND reason IS DISTINCT FROM 'BEFORE_ACTIVATION')
               OR (active_order_id IS NOT NULL AND block_number > activation_height
                   AND amount_wei <> active_amount AND reason IS DISTINCT FROM 'AMOUNT_MISMATCH')
               OR (active_order_id IS NOT NULL AND block_number > activation_height
                   AND amount_wei = active_amount)
        ),
        'firstEligibleDepositMismatches', (SELECT count(*) FROM ledger.orders o
            JOIN ledger.deposits matched ON matched.order_id = o.id
            JOIN ledger.audit_events activated ON activated.event_type = 'ORDER_ACTIVATED'
                AND activated.object_id = o.id::text
            JOIN ledger.audit_events closed ON closed.event_type = 'ORDER_CLOSED'
                AND closed.object_id = o.id::text
            WHERE EXISTS (
                SELECT 1 FROM ledger.deposits earlier
                JOIN ledger.audit_events posted ON posted.event_type = 'DEPOSIT_POSTED'
                    AND posted.object_id = earlier.id::text
                    AND posted.block_number = earlier.block_number AND posted.tx_hash = earlier.tx_hash
                WHERE earlier.credit_account = 'LIABILITY_UNRECOGNIZED'
                  AND earlier.to_address = o.recipient AND earlier.amount_wei = o.amount_wei
                  AND earlier.block_number > o.activation_height
                  AND (earlier.block_number < matched.block_number
                       OR (earlier.block_number = matched.block_number AND earlier.tx_index < matched.tx_index))
                  AND activated.created_at < posted.created_at
                  AND posted.created_at < closed.created_at
            ))
    )
$function$;
