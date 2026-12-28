-- Read-only evidence for ledgerctl verify-chain. The scanner role can compare
-- the complete persisted block commitment and accepted candidate set without
-- receiving direct SELECT privileges on the financial journal tables.
CREATE FUNCTION ledger.read_block(p_block_number bigint) RETURNS jsonb
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
    SELECT jsonb_build_object(
        'number', b.block_number::text,
        'hash', '0x' || encode(b.block_hash, 'hex'),
        'parentHash', '0x' || encode(b.parent_hash, 'hex'),
        'transactionsRoot', '0x' || encode(b.transactions_root, 'hex'),
        'receiptsRoot', '0x' || encode(b.receipts_root, 'hex'),
        'timestamp', b.block_timestamp::text,
        'transactionCount', b.transaction_count::text,
        'receiptsVerified', b.receipts_verified,
        'candidates', coalesce((
            SELECT jsonb_agg(jsonb_build_object(
                'txHash', '0x' || encode(d.tx_hash, 'hex'),
                'blockHash', '0x' || encode(d.block_hash, 'hex'),
                'from', '0x' || encode(d.from_address, 'hex'),
                'to', '0x' || encode(d.to_address, 'hex'),
                'amountWei', d.amount_wei::text,
                'txIndex', d.tx_index,
                'receiptStatus', d.receipt_status
            ) ORDER BY d.tx_index)
            FROM ledger.deposits d
            WHERE d.block_number = b.block_number
        ), '[]'::jsonb)
    )
    FROM ledger.blocks b
    WHERE b.block_number = p_block_number
$function$;

REVOKE ALL ON FUNCTION ledger.read_block(bigint)
    FROM PUBLIC, ledger_api, ledger_scanner, ledger_reconcile, ledger_backup;
GRANT EXECUTE ON FUNCTION ledger.read_block(bigint) TO ledger_scanner;
