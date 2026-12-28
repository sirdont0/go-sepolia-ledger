-- Extend reconciliation to cover the immutable initial identity event and
-- the provider quorum invariants used when an order activation was recorded.
-- Preserve the previous report as a private core routine and expose one
-- stable, least-privilege entry point to scanner/reconcile roles.

ALTER FUNCTION ledger.reconcile() RENAME TO reconcile_core;

CREATE FUNCTION ledger.reconcile_extended() RETURNS jsonb
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
    SELECT jsonb_build_object(
        'activationAnchorMismatches', (SELECT count(*) FROM ledger.orders o
            WHERE o.activation_height <> greatest(o.provider_a_height, o.provider_b_height)
               OR abs(o.provider_a_height - o.provider_b_height) > 8
               OR (o.provider_a_height >= o.provider_b_height AND o.activation_source <> 'rpc-a')
               OR (o.provider_b_height > o.provider_a_height AND o.activation_source <> 'rpc-b')),
        'activationAuditMismatches', (SELECT count(*) FROM ledger.orders o
            WHERE (SELECT count(*) FROM ledger.audit_events a
                WHERE a.event_type = 'ORDER_ACTIVATED'
                  AND a.object_id = o.id::text
                  AND a.block_number = o.activation_height
                  AND a.tx_hash IS NULL
                  AND a.metadata ->> 'amountWei' = '10000000000000000'
                  AND a.metadata ->> 'activationHash' = encode(o.activation_hash, 'hex')
                  AND a.metadata ->> 'activationSource' = o.activation_source
                  AND a.metadata ->> 'providerAHeight' = o.provider_a_height::text
                  AND a.metadata ->> 'providerBHeight' = o.provider_b_height::text
                  AND pg_input_is_valid(a.metadata ->> 'observedAt', 'timestamp with time zone')
                  AND (a.metadata ->> 'observedAt')::timestamptz = o.activation_observed_at) <> 1),
        'initializationAuditMismatches', (SELECT CASE WHEN (
            SELECT count(*) FROM ledger.audit_events a
            WHERE a.event_type = 'LEDGER_INITIALIZED'
              AND a.object_id = 'scanner_state'
              AND a.block_number = s.anchor_number
              AND a.tx_hash IS NULL
              AND a.metadata ->> 'chainId' = s.chain_id::text
              AND a.metadata ->> 'recipient' = encode(s.recipient, 'hex')
              AND a.metadata ->> 'anchorHash' = encode(s.anchor_hash, 'hex')
        ) = 1 THEN 0 ELSE 1 END
        FROM ledger.scanner_state s WHERE s.singleton)
    )
$function$;

CREATE FUNCTION ledger.reconcile() RETURNS jsonb
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, ledger, pg_temp
AS $function$
    SELECT ledger.reconcile_core() || ledger.reconcile_extended()
$function$;

REVOKE ALL ON FUNCTION ledger.reconcile_core() FROM PUBLIC, ledger_api, ledger_scanner, ledger_reconcile, ledger_backup;
REVOKE ALL ON FUNCTION ledger.reconcile_extended() FROM PUBLIC, ledger_api, ledger_scanner, ledger_reconcile, ledger_backup;
REVOKE ALL ON FUNCTION ledger.reconcile() FROM PUBLIC, ledger_api, ledger_scanner, ledger_reconcile, ledger_backup;
GRANT EXECUTE ON FUNCTION ledger.reconcile() TO ledger_scanner, ledger_reconcile;
