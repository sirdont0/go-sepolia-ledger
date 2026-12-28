#!/bin/bash
set -Eeuo pipefail
cd "$(dirname "$0")/.."
mkdir -p .tools/bin
export GOBIN="$PWD/.tools/bin" GOTOOLCHAIN=go1.27.5
go install honnef.co/go/tools/cmd/staticcheck@v0.8.2
go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
go install github.com/securego/gosec/v2/cmd/gosec@v2.31.0
go install github.com/zricethezav/gitleaks/v8@v8.30.1
go install github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0
