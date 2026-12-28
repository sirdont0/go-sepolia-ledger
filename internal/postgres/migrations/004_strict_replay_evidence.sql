-- Require a one-to-one candidate replay, including each candidate block hash.
-- Persist only known integrity reason codes instead of arbitrary database error text.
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
    BEGIN
        SELECT * INTO v_state FROM ledger.scanner_state WHERE singleton FOR UPDATE;
        IF NOT FOUND THEN
            RETURN 'not_initialized';
        END IF;
        IF v_state.status = 'HALTED' THEN
            RETURN 'halted';
        END IF;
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
                IF EXISTS (SELECT 1 FROM ledger.orders WHERE state = 'ACTIVE' AND amount_wei = v_amount AND p_block_number <= activation_height) THEN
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
            END IF;
            INSERT INTO ledger.audit_events(event_type, object_id, block_number, tx_hash, metadata)
            VALUES ('DEPOSIT_POSTED', v_deposit_id::text, p_block_number, v_tx_hash,
                    jsonb_build_object('creditAccount', v_account, 'amountWei', v_amount::text, 'reason', v_reason));
        END LOOP;

        UPDATE ledger.scanner_state SET cursor_number = p_block_number, cursor_hash = p_block_hash,
               status = 'READY', integrity_error = NULL, updated_at = clock_timestamp()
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
