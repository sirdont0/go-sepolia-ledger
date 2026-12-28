-- Keep cursor ordering numeric even when the projected block number is text.
-- Qualifying page columns prevents ORDER BY from resolving the output alias
-- (e.g. comparing block 1000 with block 999 lexicographically).
CREATE OR REPLACE FUNCTION ledger.read_deposit_page(p_before_block bigint, p_before_index integer) RETURNS jsonb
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
        'nextBeforeBlock', (SELECT p.block_number::text FROM page p ORDER BY p.block_number, p.tx_index LIMIT 1),
        'nextBeforeIndex', (SELECT p.tx_index FROM page p ORDER BY p.block_number, p.tx_index LIMIT 1)
    ));
END;
$function$;
