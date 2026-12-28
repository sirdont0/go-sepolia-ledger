#!/bin/bash
set -Eeuo pipefail
cd "$(dirname "$0")/.."
export GOTOOLCHAIN=go1.27.5 GOFLAGS=-buildvcs=false
umask 077
./scripts/install-security-tools.sh
mkdir -p .tools/reports .tools/build .tools/trivy-cache
# Keep generated scratch files in the ignored .tools/ directory out of source
# analysis. The maintained Go packages live only under cmd/ and internal/.
source_packages=(./cmd/... ./internal/...)
.tools/bin/staticcheck "${source_packages[@]}"
.tools/bin/gosec -fmt=json -out=.tools/reports/gosec-final.json "${source_packages[@]}"
.tools/bin/gitleaks dir --config .gitleaks.toml --redact --no-banner --report-format json --report-path .tools/reports/gitleaks.json .
# go/packages probes release tags with GO111MODULE=off. Resolve the real
# pinned toolchain first so a launcher/shim cannot select an older language
# version for that probe. Source scan and deployed binaries are both gates.
export PATH="$(go env GOROOT)/bin:$PATH"
.tools/bin/govulncheck "${source_packages[@]}" | tee .tools/reports/govulncheck-source.txt
# Trivy additionally checks the full dependency inventory, including unused symbols.
for app in ledger ledgerctl; do
  go build -o ".tools/build/$app" "./cmd/$app"
  .tools/bin/govulncheck -mode=binary ".tools/build/$app" | tee ".tools/reports/govulncheck-$app.txt"
done
.tools/bin/cyclonedx-gomod mod -json -output sbom.json
trivy_image='aquasec/trivy@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36'
trivy() {
  docker run --rm -v "$PWD:/workspace:ro" -v "$PWD/.tools/trivy-cache:/root/.cache/trivy" "$trivy_image" "$@"
}
trivy fs --scanners vuln,secret,misconfig --skip-dirs /workspace/.tools --skip-dirs /workspace/backups --skip-files /workspace/.env --exit-code 1 --format json /workspace > .tools/reports/trivy-fs.json
docker build -t sepolia-ledger:local-verification .
# Use an image archive rather than giving a scanner access to the Docker socket.
docker save sepolia-ledger:local-verification -o .tools/ledger-image.tar
trivy image --input /workspace/.tools/ledger-image.tar --scanners vuln,secret --exit-code 1 --format json > .tools/reports/trivy-image.json
echo 'Security checks passed; reports in .tools/reports and SBOM in sbom.json.'
