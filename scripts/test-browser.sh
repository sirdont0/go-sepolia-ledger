#!/bin/bash
set -Eeuo pipefail
cd "$(dirname "$0")/.."
root="$PWD"
umask 077
for tool in docker openssl python3 curl npx lsof; do
  command -v "$tool" >/dev/null 2>&1 || { echo "$tool is required" >&2; exit 1; }
done
project="ledger-browser-audit-$(openssl rand -hex 5)"
envfile=$(mktemp)
chmod 600 "$envfile"
export PLAYWRIGHT_CLI_SESSION="$project"
pwcli() { npx --yes --package @playwright/cli@0.1.27 playwright-cli --session "$project" "$@"; }
compose() { docker compose --env-file "$envfile" --project-name "$project" -f "$root/compose.yaml" "$@"; }
cleanup() { pwcli close >/dev/null 2>&1 || true; compose down --volumes --remove-orphans >/dev/null 2>&1 || true; rm -f "$envfile"; }
trap cleanup EXIT
if lsof -nP -iTCP:8080 -sTCP:LISTEN >/dev/null 2>&1; then echo 'port 8080 in use; no changes made'; exit 1; fi
{
 echo "LEDGER_RECEIVER=0x$(openssl rand -hex 20)"
 echo 'POSTGRES_USER=postgres'
 echo 'POSTGRES_DB=sepolia_ledger'
 for name in POSTGRES_PASSWORD LEDGER_MIGRATOR_PASSWORD SCANNER_DB_PASSWORD API_DB_PASSWORD RECONCILE_DB_PASSWORD BACKUP_DB_PASSWORD; do echo "$name=$(openssl rand -hex 32)"; done
 echo 'LEDGER_POLL_INTERVAL=3s'
} > "$envfile"
unset LEDGER_RECEIVER POSTGRES_USER POSTGRES_DB POSTGRES_PASSWORD LEDGER_MIGRATOR_PASSWORD SCANNER_DB_PASSWORD API_DB_PASSWORD RECONCILE_DB_PASSWORD BACKUP_DB_PASSWORD LEDGER_POLL_INTERVAL LEDGER_RPC_URL_A LEDGER_RPC_URL_B LEDGER_RPC_TIMEOUT
if ! compose up --build -d; then
  compose logs --tail 20 bootstrap ledger >&2 || true
  exit 1
fi
for n in $(seq 1 60); do if curl -fsS http://127.0.0.1:8080/readyz >/dev/null 2>&1; then break; fi; if [[ "$n" == 60 ]]; then echo 'readiness timeout'; compose logs --tail 10 ledger; exit 1; fi; sleep 2; done
id=$(compose ps -q ledger)
docker inspect --format 'user={{.Config.User}} readonly={{.HostConfig.ReadonlyRootfs}} caps={{json .HostConfig.CapDrop}} published={{json .HostConfig.PortBindings}}' "$id"
compose ps
curl -fsS http://127.0.0.1:8080/api/v1/state | python3 -c 'import json,sys;s=json.load(sys.stdin);assert s["scanner"]["status"]=="READY" and s["totalDeposits"]=="0" and all(v=="0" for v in s["balances"].values());print("fresh ledger: READY, zero balances")'
mkdir -p "$root/.tools"
cd "$root/.tools"
pwcli open http://127.0.0.1:8080
pwcli resize 390 844
pwcli snapshot
pwcli run-code 'async page => {const button=page.getByRole("button",{name:"Активировать поручение"});await button.waitFor();await page.waitForFunction(()=>!document.getElementById("activate-order").disabled);await button.click();await page.getByText("Поручение активно",{exact:true}).waitFor();if(await page.evaluate(()=>document.documentElement.scrollWidth>innerWidth)) throw Error("mobile overflow");console.log("browser actual activation and mobile viewport passed");}'
active_id() { curl -fsS http://127.0.0.1:8080/api/v1/state | python3 -c 'import json,sys;s=json.load(sys.stdin);assert s["activeOrder"]["state"]=="ACTIVE";print(s["activeOrder"]["id"])'; }
order_before=$(active_id)
compose restart ledger
for n in $(seq 1 40); do if curl -fsS http://127.0.0.1:8080/readyz >/dev/null 2>&1; then break; fi; if [[ "$n" == 40 ]];then exit 1;fi;sleep 2;done
test "$order_before" = "$(active_id)"
echo "Active order ID preserved across restart"
pwcli run-code 'async page => {await page.reload();await page.getByText("Поручение активно",{exact:true}).waitFor(); console.log("browser activation preserved after restart");const base=await (await page.request.get(new URL("/api/v1/state",page.url()).href)).json();const item={txHash:"0x"+"a".repeat(64),blockNumber:"100",txIndex:2,amountWei:"10000000000000001",creditAccount:"LIABILITY_CLIENT",reason:null}; const malicious={...item,txHash:"javascript:alert(1)",blockNumber:"<img src=x onerror=alert(1)>",reason:"<script>alert(1)</script>"}; const fixture={...base,scanner:{...base.scanner,status:"READY",updatedAt:new Date().toISOString()},activeOrder:null,balances:{clientWei:"10000000000000001",unrecognizedWei:"20000000000000000",assetDebitWei:"30000000000000001"},deposits:[item,malicious],totalDeposits:"101",depositPage:{hasMore:true,nextBeforeBlock:"100",nextBeforeIndex:1}}; let stale=false; await page.route("**/api/v1/state",route=>route.fulfill({json:{...fixture,scanner:{...fixture.scanner,updatedAt:stale?"2000-01-01T00:00:00Z":new Date().toISOString()}}})); await page.route("**/api/v1/deposits?*",route=>route.fulfill({json:{items:[{...item,blockNumber:"99",amountWei:"1",creditAccount:"LIABILITY_UNRECOGNIZED"}],hasMore:false}})); await page.reload();await page.getByText("0.010000000000000001 ETH",{exact:true}).first().waitFor();if(await page.locator("#deposits-body a").count()!==1 || await page.locator("#deposits-body img, #deposits-body script").count())throw Error("unsafe DOM");if(await page.locator("#deposits-body a").getAttribute("href")!=="https://sepolia.etherscan.io/tx/0x"+"a".repeat(64))throw Error("wrong explorer link");await page.getByRole("button",{name:"Ранее"}).click();await page.getByText("0.000000000000000001 ETH",{exact:true}).waitFor();if(!await page.getByRole("button",{name:"Ранее"}).isDisabled())throw Error("last page enabled");await page.getByRole("button",{name:"Последние"}).click();await page.getByText("<img src=x onerror=alert(1)>",{exact:true}).waitFor();stale=true;await page.reload();await page.getByText("Ожидание / деградация",{exact:true}).waitFor();if(!await page.getByRole("button",{name:"Активировать поручение"}).isDisabled())throw Error("stale activation enabled");console.log("browser fixture: exact Wei display, escaped hostile strings, fixed explorer, pagination, stale heartbeat passed");}'
console_report=$(pwcli console error)
printf "%s\n" "$console_report"
grep -q "Errors: 0" <<< "$console_report"
compose exec -T ledger /app/ledgerctl verify-chain
compose run --rm reconcile
printf '\nCompose/browser audit passed.\n'
