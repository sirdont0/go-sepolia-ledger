-- Do not rely on SQL predicate evaluation order when casting untrusted audit
-- metadata. A malformed observedAt must be reported as an invariant mismatch,
-- never allowed to abort the entire reconciliation query.
CREATE OR REPLACE FUNCTION ledger.reconcile_extended() RETURNS jsonb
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
                  AND CASE
                      WHEN pg_input_is_valid(a.metadata ->> 'observedAt', 'timestamp with time zone')
                      THEN (a.metadata ->> 'observedAt')::timestamptz = o.activation_observed_at
                      ELSE false
                  END) <> 1),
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
