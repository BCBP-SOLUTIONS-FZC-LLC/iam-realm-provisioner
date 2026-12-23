#!/usr/bin/env bash
# OWASP Dependency-Check for iam-realm-provisioner's Go module (go.mod).
#
# The CLI release is downloaded at a pinned version and checked against a pinned
# SHA-256 before it runs. The Go module analyzer is experimental in
# Dependency-Check, so this scan complements Trivy and govulncheck, which stay
# the primary gates; it blocks on CVSS >= 7.0. Suppressions only through
# config/dependency-check-suppressions.xml (reason, owner, expiry).
#
# Needs NVD_API_KEY: without it the NVD download takes hours, so the script
# fails by design. Needs java (the runner has it) and go in PATH (the analyzer
# runs `go list`).
#
# Usage: DEPCHECK_HOME=<dir> bash .github/scripts/dependency-check.sh
set -euo pipefail

VERSION="13.1.0"
SHA256="978733c2db2c55f60638deb2ea35f5dd05873e8417f408493f1e54aa7b4a525d"
URL="https://github.com/dependency-check/DependencyCheck/releases/download/v${VERSION}/dependency-check-${VERSION}-release.zip"
CVSS_FAIL="${CVSS_FAIL:-7.0}"

if [ -z "${NVD_API_KEY:-}" ]; then
  echo "::error title=Dependency-Check::secret NVD_API_KEY is not set, so dependency-check cannot download the NVD data in reasonable time"
  exit 1
fi

home="${DEPCHECK_HOME:-${RUNNER_TEMP:-/tmp}/dependency-check}"
mkdir -p "$home"
zip="$home/dc.zip"
if [ ! -x "$home/dependency-check/bin/dependency-check.sh" ]; then
  curl -fsSL --retry 3 -o "$zip" "$URL"
  echo "${SHA256}  ${zip}" | sha256sum -c -
  unzip -q -o "$zip" -d "$home"
fi

mkdir -p target
exec "$home/dependency-check/bin/dependency-check.sh" \
  --project iam-realm-provisioner \
  --scan go.mod \
  --enableExperimental \
  --failOnCVSS "$CVSS_FAIL" \
  --suppression config/dependency-check-suppressions.xml \
  --nvdApiKey "$NVD_API_KEY" \
  --nvdApiDelay 1000 \
  --nvdMaxRetryCount 10 \
  --disableOssIndex \
  --data "$home/data" \
  --format HTML --format JSON \
  --out target
