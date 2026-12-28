-- Keyset pagination, bounded read-only history, and exact integer ETH formatting.
CREATE FUNCTION ledger.read_deposit_page(p_before_block bigint, p_before_index integer) RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
BEGIN
    IF (p_before_block IS NULL) <> (p_before_index IS NULL)
        OR p_before_block < 0 OR p_before_index < 0 THEN
        RAISE EXCEPTION 'invalid deposit cursor' USING ERRCODE = '22023';
    END IF;
    RETURN (WITH candidates AS MATERIALIZED (
        SELECT * FROM ledger.deposits
        WHERE p_before_block IS NULL OR (block_number, tx_index) < (p_before_block, p_before_index)
        ORDER BY block_number DESC, tx_index DESC LIMIT 101
    ), page AS MATERIALIZED (
        SELECT * FROM candidates ORDER BY block_number DESC, tx_index DESC LIMIT 100
    ) SELECT jsonb_build_object(
        'items', coalesce((SELECT jsonb_agg(jsonb_build_object(
            'txHash', '0x' || encode(d.tx_hash, 'hex'),
            'blockNumber', d.block_number::text,
            'blockHash', '0x' || encode(d.block_hash, 'hex'),
            'txIndex', d.tx_index,
            'from', '0x' || encode(d.from_address, 'hex'),
            'to', '0x' || encode(d.to_address, 'hex'),
            'amountWei', d.amount_wei::text,
            'amountEther', CASE WHEN mod(d.amount_wei, 1000000000000000000) = 0
                THEN div(d.amount_wei, 1000000000000000000)::text
                ELSE div(d.amount_wei, 1000000000000000000)::text || '.' || rtrim(lpad(mod(d.amount_wei, 1000000000000000000)::text, 18, '0'), '0') END,
            'creditAccount', d.credit_account,
            'reason', d.reason,
            'receiptStatus', d.receipt_status,
            'createdAt', d.created_at
        ) ORDER BY d.block_number DESC, d.tx_index DESC) FROM page d), '[]'::jsonb),
        'hasMore', (SELECT count(*) > 100 FROM candidates),
        'nextBeforeBlock', (SELECT block_number::text FROM page ORDER BY block_number, tx_index LIMIT 1),
        'nextBeforeIndex', (SELECT tx_index FROM page ORDER BY block_number, tx_index LIMIT 1)
    ));
END;
$function$;
REVOKE ALL ON FUNCTION ledger.read_deposit_page(bigint, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ledger.read_deposit_page(bigint, integer) TO ledger_api;

CREATE OR REPLACE FUNCTION ledger.read_snapshot() RETURNS jsonb
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
    WITH page AS MATERIALIZED (SELECT ledger.read_deposit_page(NULL, NULL) AS data)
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
        'deposits', page.data->'items',
        'depositPage', page.data - 'items',
        'totalDeposits', (SELECT count(*)::text FROM ledger.deposits),
        'balances', jsonb_build_object(
            'clientWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.credit_account = 'LIABILITY_CLIENT'), '0'),
            'unrecognizedWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.credit_account = 'LIABILITY_UNRECOGNIZED'), '0'),
            'assetDebitWei', coalesce((SELECT sum(d.amount_wei)::text FROM ledger.postings p JOIN ledger.deposits d ON d.id = p.deposit_id WHERE p.debit_account = 'ASSET_SEPOLIA_ETH'), '0')
        )
    ) FROM page
$function$;
