DO $roles$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_scanner') THEN
        CREATE ROLE ledger_scanner LOGIN NOINHERIT;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_api') THEN
        CREATE ROLE ledger_api LOGIN NOINHERIT;
    END IF;
END
$roles$;

CREATE SCHEMA ledger AUTHORIZATION CURRENT_USER;
REVOKE ALL ON SCHEMA ledger FROM PUBLIC;
GRANT USAGE ON SCHEMA ledger TO ledger_scanner, ledger_api;

CREATE DOMAIN ledger.wei_positive AS numeric
    NOT NULL
    CHECK (
        VALUE = trunc(VALUE)
        AND VALUE >= 1
        AND VALUE <= 115792089237316195423570985008687907853269984665640564039457584007913129639935
    );

CREATE TABLE ledger.scanner_state (
    singleton       boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    chain_id        bigint NOT NULL CHECK (chain_id = 11155111),
    genesis_hash    bytea NOT NULL CHECK (octet_length(genesis_hash) = 32),
    recipient       bytea NOT NULL CHECK (octet_length(recipient) = 20 AND recipient <> decode(repeat('00', 20), 'hex')),
    anchor_number   bigint NOT NULL CHECK (anchor_number >= 0),
    anchor_hash     bytea NOT NULL CHECK (octet_length(anchor_hash) = 32),
    cursor_number   bigint NOT NULL CHECK (cursor_number >= anchor_number),
    cursor_hash     bytea NOT NULL CHECK (octet_length(cursor_hash) = 32),
    status          text NOT NULL DEFAULT 'READY' CHECK (status IN ('READY', 'DEGRADED', 'HALTED')),
    integrity_error text,
    initialized_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((status = 'HALTED' AND integrity_error IS NOT NULL) OR (status <> 'HALTED'))
);

CREATE TABLE ledger.blocks (
    block_number      bigint PRIMARY KEY CHECK (block_number >= 0),
    block_hash        bytea NOT NULL UNIQUE CHECK (octet_length(block_hash) = 32),
    parent_hash       bytea NOT NULL CHECK (octet_length(parent_hash) = 32),
    transactions_root bytea NOT NULL CHECK (octet_length(transactions_root) = 32),
    receipts_root     bytea NOT NULL CHECK (octet_length(receipts_root) = 32),
    block_timestamp  bigint NOT NULL CHECK (block_timestamp >= 0),
    transaction_count integer NOT NULL CHECK (transaction_count >= 0),
    receipts_verified boolean NOT NULL CHECK (receipts_verified),
    applied_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (block_number, block_hash)
);

CREATE TABLE ledger.orders (
    id                uuid PRIMARY KEY,
    idempotency_key   uuid NOT NULL UNIQUE,
    chain_id          bigint NOT NULL CHECK (chain_id = 11155111),
    recipient         bytea NOT NULL CHECK (octet_length(recipient) = 20),
    amount_wei        ledger.wei_positive NOT NULL CHECK (amount_wei = 10000000000000000),
    state             text NOT NULL CHECK (state IN ('ACTIVE', 'CLOSED')),
    activation_height bigint NOT NULL CHECK (activation_height >= 0),
    activation_hash   bytea NOT NULL CHECK (octet_length(activation_hash) = 32),
    activation_source text NOT NULL CHECK (activation_source IN ('rpc-a', 'rpc-b')),
    provider_a_height bigint NOT NULL CHECK (provider_a_height >= 0),
    provider_b_height bigint NOT NULL CHECK (provider_b_height >= 0),
    activation_observed_at timestamptz NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
    closed_at         timestamptz,
    CHECK ((state = 'ACTIVE' AND closed_at IS NULL) OR (state = 'CLOSED' AND closed_at IS NOT NULL))
);

CREATE UNIQUE INDEX orders_one_active_idx ON ledger.orders ((state)) WHERE state = 'ACTIVE';

CREATE TABLE ledger.deposits (
    id              bigserial PRIMARY KEY,
    chain_id        bigint NOT NULL CHECK (chain_id = 11155111),
    tx_hash         bytea NOT NULL CHECK (octet_length(tx_hash) = 32),
    block_number    bigint NOT NULL,
    block_hash      bytea NOT NULL CHECK (octet_length(block_hash) = 32),
    tx_index        integer NOT NULL CHECK (tx_index >= 0),
    from_address    bytea NOT NULL CHECK (octet_length(from_address) = 20),
    to_address      bytea NOT NULL CHECK (octet_length(to_address) = 20),
    amount_wei      ledger.wei_positive NOT NULL,
    receipt_status  smallint NOT NULL CHECK (receipt_status = 1),
    credit_account  text NOT NULL CHECK (credit_account IN ('LIABILITY_CLIENT', 'LIABILITY_UNRECOGNIZED')),
    reason          text CHECK (reason IN ('NO_ACTIVE_ORDER', 'AMOUNT_MISMATCH', 'BEFORE_ACTIVATION')),
    order_id        uuid REFERENCES ledger.orders(id) ON DELETE RESTRICT,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (chain_id, tx_hash),
    UNIQUE (block_number, tx_index),
    UNIQUE (order_id),
    FOREIGN KEY (block_number, block_hash) REFERENCES ledger.blocks(block_number, block_hash) ON DELETE RESTRICT,
    CHECK (
        (credit_account = 'LIABILITY_CLIENT' AND order_id IS NOT NULL AND reason IS NULL)
        OR (credit_account = 'LIABILITY_UNRECOGNIZED' AND order_id IS NULL AND reason IS NOT NULL)
    )
);

CREATE TABLE ledger.postings (
    deposit_id     bigint PRIMARY KEY REFERENCES ledger.deposits(id) ON DELETE RESTRICT,
    debit_account text NOT NULL CHECK (debit_account = 'ASSET_SEPOLIA_ETH'),
    credit_account text NOT NULL CHECK (credit_account IN ('LIABILITY_CLIENT', 'LIABILITY_UNRECOGNIZED')),
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE ledger.audit_events (
    id          bigserial PRIMARY KEY,
    event_type  text NOT NULL CHECK (length(event_type) BETWEEN 1 AND 64),
    object_id   text,
    block_number bigint,
    tx_hash     bytea CHECK (tx_hash IS NULL OR octet_length(tx_hash) = 32),
    metadata    jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE FUNCTION ledger.initialize_scanner(
    p_chain_id bigint,
    p_genesis_hash bytea,
    p_recipient bytea,
    p_anchor_number bigint,
    p_anchor_hash bytea
) RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
DECLARE
    v_state ledger.scanner_state%ROWTYPE;
BEGIN
    IF p_chain_id IS DISTINCT FROM 11155111 OR p_genesis_hash IS NULL OR octet_length(p_genesis_hash) <> 32
       OR p_recipient IS NULL OR octet_length(p_recipient) <> 20
       OR p_recipient = decode(repeat('00', 20), 'hex') OR p_anchor_number IS NULL OR p_anchor_number < 0
       OR p_anchor_hash IS NULL OR octet_length(p_anchor_hash) <> 32 THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'invalid_initial_identity';
    END IF;
    SELECT * INTO v_state FROM ledger.scanner_state WHERE singleton FOR UPDATE;
    IF NOT FOUND THEN
        INSERT INTO ledger.scanner_state(singleton, chain_id, genesis_hash, recipient, anchor_number, anchor_hash, cursor_number, cursor_hash)
        VALUES (true, p_chain_id, p_genesis_hash, p_recipient, p_anchor_number, p_anchor_hash, p_anchor_number, p_anchor_hash);
        INSERT INTO ledger.audit_events(event_type, object_id, block_number, metadata)
        VALUES ('LEDGER_INITIALIZED', 'scanner_state', p_anchor_number,
                jsonb_build_object('chainId', p_chain_id, 'recipient', encode(p_recipient, 'hex'), 'anchorHash', encode(p_anchor_hash, 'hex')));
        RETURN;
    END IF;
    IF v_state.chain_id <> p_chain_id OR v_state.genesis_hash <> p_genesis_hash OR v_state.recipient <> p_recipient
       OR v_state.anchor_number <> p_anchor_number OR v_state.anchor_hash <> p_anchor_hash THEN
        RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'persisted_ledger_identity_mismatch';
    END IF;
END
$function$;

CREATE FUNCTION ledger.activate_order(
    p_order_id uuid,
    p_idempotency_key uuid,
    p_activation_height bigint,
    p_activation_hash bytea,
    p_activation_source text,
    p_provider_a_height bigint,
    p_provider_b_height bigint,
    p_observed_at timestamptz
) RETURNS TABLE(order_id uuid, activation_height bigint, replayed boolean)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
DECLARE
    v_state ledger.scanner_state%ROWTYPE;
    v_existing ledger.orders%ROWTYPE;
BEGIN
    SELECT * INTO v_state FROM ledger.scanner_state WHERE singleton FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'ledger_not_initialized';
    END IF;
    SELECT * INTO v_existing FROM ledger.orders WHERE idempotency_key = p_idempotency_key;
    IF FOUND THEN
        RETURN QUERY SELECT v_existing.id, v_existing.activation_height, true;
        RETURN;
    END IF;
    IF v_state.status = 'HALTED' THEN
        RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'ledger_halted';
    END IF;
    IF p_order_id IS NULL OR p_idempotency_key IS NULL
       OR p_activation_height IS NULL OR p_activation_height < v_state.cursor_number OR p_activation_height < 0
       OR p_activation_hash IS NULL OR octet_length(p_activation_hash) <> 32
       OR p_activation_source IS NULL OR p_activation_source NOT IN ('rpc-a', 'rpc-b')
       OR p_provider_a_height IS NULL OR p_provider_a_height < 0 OR p_provider_b_height IS NULL OR p_provider_b_height < 0
       OR abs(p_provider_a_height - p_provider_b_height) > 8
       OR p_activation_height <> greatest(p_provider_a_height, p_provider_b_height)
       OR p_observed_at IS NULL OR p_observed_at < clock_timestamp() - interval '15 seconds'
       OR p_observed_at > clock_timestamp() + interval '1 second'
       OR (p_provider_a_height >= p_provider_b_height AND p_activation_source <> 'rpc-a')
       OR (p_provider_b_height > p_provider_a_height AND p_activation_source <> 'rpc-b') THEN
        RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'stale_or_invalid_activation_anchor';
    END IF;
    IF EXISTS (SELECT 1 FROM ledger.orders WHERE state = 'ACTIVE') THEN
        RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'active_order_exists';
    END IF;
    INSERT INTO ledger.orders(id, idempotency_key, chain_id, recipient, amount_wei, state, activation_height, activation_hash,
                              activation_source, provider_a_height, provider_b_height, activation_observed_at)
    VALUES (p_order_id, p_idempotency_key, v_state.chain_id, v_state.recipient, 10000000000000000, 'ACTIVE', p_activation_height,
            p_activation_hash, p_activation_source, p_provider_a_height, p_provider_b_height, p_observed_at);
    INSERT INTO ledger.audit_events(event_type, object_id, block_number, metadata)
    VALUES ('ORDER_ACTIVATED', p_order_id::text, p_activation_height,
            jsonb_build_object('amountWei', '10000000000000000', 'activationHash', encode(p_activation_hash, 'hex'),
                               'activationSource', p_activation_source, 'providerAHeight', p_provider_a_height,
                               'providerBHeight', p_provider_b_height, 'observedAt', p_observed_at));
    RETURN QUERY SELECT p_order_id, p_activation_height, false;
EXCEPTION WHEN unique_violation THEN
    RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'active_order_exists_or_idempotency_conflict';
END
$function$;

CREATE FUNCTION ledger.lookup_activation(p_idempotency_key uuid)
RETURNS TABLE(order_id uuid, activation_height bigint)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
    SELECT o.id, o.activation_height
    FROM ledger.orders o
    WHERE o.idempotency_key = p_idempotency_key
$function$;

CREATE FUNCTION ledger.apply_block(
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
               AND NOT EXISTS (
                    SELECT 1
                    FROM jsonb_array_elements(p_candidates) AS candidate(value)
                    WHERE NOT EXISTS (
                        SELECT 1 FROM ledger.deposits d
                        WHERE d.chain_id = v_state.chain_id
                          AND d.tx_hash = decode(substr(candidate.value ->> 'txHash', 3), 'hex')
                          AND d.block_number = p_block_number
                          AND d.block_hash = p_block_hash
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
        GET STACKED DIAGNOSTICS v_error = MESSAGE_TEXT;
        UPDATE ledger.scanner_state SET status = 'HALTED', integrity_error = left(v_error, 500), updated_at = clock_timestamp()
        WHERE singleton;
        INSERT INTO ledger.audit_events(event_type, object_id, block_number, metadata)
        VALUES ('INTEGRITY_HALTED', 'scanner_state', p_block_number,
                jsonb_build_object('reason', left(v_error, 500)));
        RETURN 'halted';
    END;
END
$function$;

CREATE FUNCTION ledger.latch_integrity_failure(p_reason text) RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
BEGIN
    UPDATE ledger.scanner_state
    SET status = 'HALTED', integrity_error = left(coalesce(p_reason, 'unspecified integrity failure'), 500), updated_at = clock_timestamp()
    WHERE singleton AND status <> 'HALTED';
    IF FOUND THEN
        INSERT INTO ledger.audit_events(event_type, object_id, metadata)
        VALUES ('INTEGRITY_HALTED', 'scanner_state', jsonb_build_object('reason', left(coalesce(p_reason, 'unspecified integrity failure'), 500)));
    END IF;
END
$function$;

CREATE FUNCTION ledger.set_scanner_status(p_status text) RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
BEGIN
    IF p_status IS NULL OR p_status NOT IN ('READY', 'DEGRADED') THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'invalid_scanner_status';
    END IF;
    UPDATE ledger.scanner_state
    SET status = p_status, updated_at = clock_timestamp()
    WHERE singleton AND status <> 'HALTED';
END
$function$;

CREATE FUNCTION ledger.read_snapshot() RETURNS jsonb
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
    SELECT jsonb_build_object(
        'scanner', (SELECT jsonb_build_object(
            'status', status,
            'chainId', chain_id::text,
            'recipient', '0x' || encode(recipient, 'hex'),
            'anchorHeight', anchor_number::text,
            'anchorHash', '0x' || encode(anchor_hash, 'hex'),
            'cursorHeight', cursor_number::text,
            'cursorHash', '0x' || encode(cursor_hash, 'hex'),
            'integrityError', integrity_error,
            'updatedAt', updated_at
        ) FROM ledger.scanner_state WHERE singleton),
        'activeOrder', (SELECT jsonb_build_object(
            'id', id,
            'state', state,
            'amountWei', amount_wei::text,
            'activationHeight', activation_height::text,
            'activationHash', '0x' || encode(activation_hash, 'hex'),
            'activationSource', activation_source,
            'providerAHeight', provider_a_height::text,
            'providerBHeight', provider_b_height::text,
            'activationObservedAt', activation_observed_at,
            'createdAt', created_at
        ) FROM ledger.orders WHERE state = 'ACTIVE' LIMIT 1),
        'orders', coalesce((SELECT jsonb_agg(jsonb_build_object(
            'id', id,
            'state', state,
            'amountWei', amount_wei::text,
            'activationHeight', activation_height::text,
            'activationHash', '0x' || encode(activation_hash, 'hex'),
            'activationSource', activation_source,
            'providerAHeight', provider_a_height::text,
            'providerBHeight', provider_b_height::text,
            'activationObservedAt', activation_observed_at,
            'createdAt', created_at,
            'closedAt', closed_at
        ) ORDER BY created_at DESC) FROM (SELECT * FROM ledger.orders ORDER BY created_at DESC LIMIT 50) recent_orders), '[]'::jsonb),
        'deposits', coalesce((SELECT jsonb_agg(jsonb_build_object(
            'txHash', '0x' || encode(d.tx_hash, 'hex'),
            'blockNumber', d.block_number::text,
            'blockHash', '0x' || encode(d.block_hash, 'hex'),
            'txIndex', d.tx_index,
            'from', '0x' || encode(d.from_address, 'hex'),
            'to', '0x' || encode(d.to_address, 'hex'),
            'amountWei', d.amount_wei::text,
            'amountEther', CASE WHEN mod(d.amount_wei, 1000000000000000000) = 0
                THEN trunc(d.amount_wei / 1000000000000000000)::text
                ELSE trunc(d.amount_wei / 1000000000000000000)::text || '.' || rtrim(lpad(mod(d.amount_wei, 1000000000000000000)::text, 18, '0'), '0') END,
            'creditAccount', d.credit_account,
            'reason', d.reason,
            'receiptStatus', d.receipt_status,
            'createdAt', d.created_at
        ) ORDER BY d.block_number DESC, d.tx_index DESC) FROM (SELECT * FROM ledger.deposits ORDER BY block_number DESC, tx_index DESC LIMIT 100) d), '[]'::jsonb),
        'balances', jsonb_build_object(
            'clientWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.credit_account = 'LIABILITY_CLIENT'), '0'),
            'unrecognizedWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.credit_account = 'LIABILITY_UNRECOGNIZED'), '0'),
            'assetDebitWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.debit_account = 'ASSET_SEPOLIA_ETH'), '0')
        )
    )
$function$;

CREATE FUNCTION ledger.reconcile() RETURNS jsonb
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
        'cursorBlockMatches', coalesce((SELECT CASE WHEN s.cursor_number = s.anchor_number THEN true ELSE EXISTS (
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
            ON b.block_number = d.block_number AND b.block_hash = d.block_hash WHERE b.block_number IS NULL),
        'closedOrdersWithoutDeposit', (SELECT count(*) FROM ledger.orders o LEFT JOIN ledger.deposits d ON d.order_id = o.id WHERE o.state = 'CLOSED' AND d.id IS NULL),
        'clientDepositsWithoutClosedOrder', (SELECT count(*) FROM ledger.deposits d LEFT JOIN ledger.orders o ON o.id = d.order_id WHERE d.credit_account = 'LIABILITY_CLIENT' AND (o.id IS NULL OR o.state <> 'CLOSED')),
        'orderMatchMismatches', (SELECT count(*) FROM ledger.deposits d LEFT JOIN ledger.orders o ON o.id = d.order_id
            WHERE d.credit_account = 'LIABILITY_CLIENT'
              AND (o.id IS NULL OR o.chain_id <> d.chain_id OR o.recipient <> d.to_address OR o.amount_wei <> d.amount_wei OR d.block_number <= o.activation_height)),
        'postingAccountMismatches', (SELECT count(*) FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id
            WHERE p.debit_account <> 'ASSET_SEPOLIA_ETH' OR p.credit_account <> d.credit_account),
        'unrecognizedShapeMismatches', (SELECT count(*) FROM ledger.deposits d
            WHERE d.credit_account = 'LIABILITY_UNRECOGNIZED' AND (d.order_id IS NOT NULL OR d.reason IS NULL))
    )
$function$;

REVOKE ALL ON ALL TABLES IN SCHEMA ledger FROM PUBLIC, ledger_api, ledger_scanner, ledger_reconcile, ledger_backup;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA ledger FROM PUBLIC, ledger_api, ledger_scanner, ledger_reconcile, ledger_backup;
GRANT SELECT ON ledger.scanner_state, ledger.blocks TO ledger_scanner;
GRANT EXECUTE ON FUNCTION ledger.initialize_scanner(bigint, bytea, bytea, bigint, bytea) TO ledger_scanner;
GRANT EXECUTE ON FUNCTION ledger.apply_block(bigint, bytea, bigint, bytea, bytea, bytea, bytea, bigint, integer, boolean, jsonb) TO ledger_scanner;
GRANT EXECUTE ON FUNCTION ledger.latch_integrity_failure(text) TO ledger_scanner;
GRANT EXECUTE ON FUNCTION ledger.set_scanner_status(text) TO ledger_scanner;
GRANT EXECUTE ON FUNCTION ledger.reconcile() TO ledger_scanner;
GRANT EXECUTE ON FUNCTION ledger.activate_order(uuid, uuid, bigint, bytea, text, bigint, bigint, timestamptz) TO ledger_api;
GRANT EXECUTE ON FUNCTION ledger.lookup_activation(uuid) TO ledger_api;
GRANT EXECUTE ON FUNCTION ledger.read_snapshot() TO ledger_api;
GRANT EXECUTE ON FUNCTION ledger.reconcile() TO ledger_reconcile;
GRANT USAGE ON SCHEMA ledger TO ledger_reconcile, ledger_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA ledger TO ledger_backup;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ledger TO ledger_backup;

