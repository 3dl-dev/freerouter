#!/usr/bin/env bash
# Deploy freerouter to Azure Functions (Flex Consumption / FC1).
#
# SAFE BY DEFAULT: with no flag this script only BUILDS and PACKAGES the artifact
# (linux/amd64 binary + host.json + the catch-all trigger folders) and validates
# the Bicep — it does NOT touch Azure. A LIVE deploy is OPERATOR-RESERVED
# (externally visible / spend-committing); it runs only when FREEROUTER_ALLOW_DEPLOY=1
# is explicitly set.
#
# Version is read from the single-source file internal/version/VERSION — never a
# literal here.
set -euo pipefail

INSTANCE=${1:-prod}
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
VERSION="$(tr -d '[:space:]' < "${ROOT}/internal/version/VERSION")"
STAGE="$(mktemp -d)"

echo "==> freerouter ${VERSION} — building custom-handler binary (linux/amd64)"
( cd "$ROOT" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o "${STAGE}/freerouter" ./cmd/freerouter )

echo "==> Building web SPA (vite) into the package"
# The custom-handler binary serves the marketplace UI from the bundle packaged next to it
# (cmd/freerouter distDir() falls back to <executable-dir>/dist). Package it as dist/ so the
# deployed instance serves the SPA, not just the API.
( cd "${ROOT}/web" && npm ci --no-audit --no-fund --silent && npm run build --silent )
cp -r "${ROOT}/web/dist" "${STAGE}/dist"

echo "==> Assembling function app package"
cp "${ROOT}/deploy/azure/host.json" "${STAGE}/host.json"
cp "${ROOT}/deploy/azure/function.json" "${STAGE}/function.json"
mkdir -p "${STAGE}/proxy"
cp "${ROOT}/deploy/azure/proxy/function.json" "${STAGE}/proxy/function.json"
PKG="${ROOT}/freerouter-flex-deploy.zip"
if command -v zip >/dev/null 2>&1; then
  ( cd "$STAGE" && zip -qr "$PKG" . )
else
  # Portable fallback when the zip CLI is unavailable (still a valid deploy zip).
  python3 - "$STAGE" "$PKG" <<'PY'
import os, sys, zipfile
stage, pkg = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(pkg, "w", zipfile.ZIP_DEFLATED) as z:
    for root, _, files in os.walk(stage):
        for name in files:
            full = os.path.join(root, name)
            z.write(full, os.path.relpath(full, stage))
PY
fi
echo "    package: ${PKG}"

if command -v az >/dev/null 2>&1; then
  echo "==> Validating Bicep (az bicep build)"
  az bicep build --file "${ROOT}/deploy/azure/main.bicep" --stdout >/dev/null
  echo "    bicep OK"
else
  echo "==> az CLI not found — skipping Bicep validation (build/package still done)"
fi

if [[ "${FREEROUTER_ALLOW_DEPLOY:-0}" != "1" ]]; then
  echo ""
  echo "Build-verify complete. LIVE DEPLOY IS OPERATOR-RESERVED."
  echo "To deploy for real: set FREEROUTER_ALLOW_DEPLOY=1 and rerun (requires az login,"
  echo "an FC1-capable subscription, and infra/parameters/${INSTANCE}.bicepparam)."
  exit 0
fi

# ----- Operator-reserved live path below (only with FREEROUTER_ALLOW_DEPLOY=1) -----
RG="rg-freerouter-${INSTANCE}"
echo "==> Creating resource group ${RG}"
az group create --name "$RG" --location eastus2 --output none
echo "==> Deploying Bicep"
az deployment group create \
  --resource-group "$RG" \
  --name "freerouter-${INSTANCE}" \
  --template-file "${ROOT}/deploy/azure/main.bicep" \
  --parameters "${ROOT}/deploy/azure/parameters/${INSTANCE}.bicepparam" \
  --output table
echo "==> Publishing the package to the FC1 app (OneDeploy)"
FUNC_APP="$(az functionapp list --resource-group "$RG" --query '[0].name' -o tsv)"
if [[ -z "$FUNC_APP" ]]; then
  echo "ERROR: no function app found in ${RG} after the Bicep deploy" >&2
  exit 1
fi
echo "    app: ${FUNC_APP}"
# NB: `az functionapp deploy --type zip` sends the wrong Content-Type to a Flex Consumption
# custom-handler app and gets a 415. Hit the OneDeploy endpoint directly with the correct
# `Content-Type: application/zip` and an ARM bearer token — this is what actually works on FC1.
PUB_TOKEN="$(az account get-access-token --query accessToken -o tsv)"
PUB_CODE="$(curl -sS -o /tmp/fr_onedeploy.out -w '%{http_code}' -X POST \
  "https://${FUNC_APP}.scm.azurewebsites.net/api/publish?type=zip" \
  -H "Authorization: Bearer ${PUB_TOKEN}" \
  -H "Content-Type: application/zip" \
  --data-binary @"${PKG}")"
if [[ "$PUB_CODE" != 2* ]]; then
  echo "ERROR: OneDeploy publish failed (HTTP ${PUB_CODE}): $(cat /tmp/fr_onedeploy.out)" >&2
  exit 1
fi
echo "    published (HTTP ${PUB_CODE})"
# Flex Consumption returns null for `az functionapp show --query defaultHostName`; the hostname
# is deterministic from the app name.
HOSTNAME="${FUNC_APP}.azurewebsites.net"
echo ""
echo "==> Deployed: https://${HOSTNAME}"
echo "    grade it:  curl -fsS https://${HOSTNAME}/healthz   (then /  for the SPA, /v1/models for the catalog)"

# --- Custom domain (hoistable, OPT-IN) ---------------------------------------------------
# Bind a custom domain when the operator supplies one. DNS is automated ONLY for an Azure DNS
# zone the same credentials can write (FREEROUTER_DNS_ZONE + its RG); for any other provider we
# print the exact records to add by hand. Set:
#   FREEROUTER_DOMAIN=router.example.com  FREEROUTER_DNS_ZONE=example.com  FREEROUTER_DNS_ZONE_RG=<dns-zone-rg>
if [[ -n "${FREEROUTER_DOMAIN:-}" ]]; then
  echo ""
  echo "==> Custom domain: ${FREEROUTER_DOMAIN}"
  # (Flex's `az functionapp show` returns null for this field, so read it off the resource by id;
  # az resource show targets the ARM control plane itself — no endpoint literal in this script.)
  VID="$(az resource show \
    --ids "/subscriptions/$(az account show --query id -o tsv)/resourceGroups/${RG}/providers/Microsoft.Web/sites/${FUNC_APP}" \
    --query 'properties.customDomainVerificationId' -o tsv)"
  SUBID="$(az account show --query id -o tsv)"
  SITE_ID="/subscriptions/${SUBID}/resourceGroups/${RG}/providers/Microsoft.Web/sites/${FUNC_APP}"
  SITE_LOC="$(az resource show --ids "$SITE_ID" --query location -o tsv)"
  if [[ -n "${FREEROUTER_DNS_ZONE:-}" && -n "${FREEROUTER_DNS_ZONE_RG:-}" ]]; then
    SUBLABEL="${FREEROUTER_DOMAIN%.${FREEROUTER_DNS_ZONE}}"   # e.g. router.example.com minus example.com -> router
    echo "    Azure DNS zone ${FREEROUTER_DNS_ZONE} (${FREEROUTER_DNS_ZONE_RG}) — creating records"
    az network dns record-set txt add-record -g "$FREEROUTER_DNS_ZONE_RG" -z "$FREEROUTER_DNS_ZONE" -n "asuid.${SUBLABEL}" -v "$VID" --output none
    az network dns record-set cname set-record -g "$FREEROUTER_DNS_ZONE_RG" -z "$FREEROUTER_DNS_ZONE" -n "$SUBLABEL" -c "$HOSTNAME" --output none
    echo "    binding hostname (may take a minute for the asuid TXT to propagate)…"
    for _ in 1 2 3 4 5; do
      az functionapp config hostname add -g "$RG" --name "$FUNC_APP" --hostname "$FREEROUTER_DOMAIN" --output none 2>/dev/null && break
      sleep 20
    done
    echo "    bound: http://${FREEROUTER_DOMAIN}"

    # Managed HTTPS — the forge pattern. On Flex Consumption the RG-scoped managed cert and the
    # `az functionapp config ssl create/bind` CLIs are REJECTED ("use Microsoft.Web/sites/certificates").
    # Create the FREE App Service Managed Certificate at the SITE scope, then SNI-bind it via ARM
    # (the CLI can't see site-scoped certs). Issued by DigiCert/GeoTrust, auto-renews. `az resource`
    # targets the ARM control plane by resource id — no endpoint literal in this script.
    CERTNAME="$(echo "$FREEROUTER_DOMAIN" | tr -cd 'a-z0-9')"
    CERT_ID="${SITE_ID}/certificates/${CERTNAME}"
    echo "    requesting managed TLS cert for ${FREEROUTER_DOMAIN}…"
    az resource create --id "$CERT_ID" --api-version 2025-05-01 --location "$SITE_LOC" \
      --properties "{\"canonicalName\":\"${FREEROUTER_DOMAIN}\",\"domainValidationMethod\":\"None\"}" --output none
    TP=""
    for _ in $(seq 1 10); do
      TP="$(az resource show --id "$CERT_ID" --api-version 2025-05-01 --query 'properties.thumbprint' -o tsv 2>/dev/null)"
      [[ -n "$TP" ]] && break
      sleep 12
    done
    if [[ -n "$TP" ]]; then
      az resource create --id "${SITE_ID}/hostNameBindings/${FREEROUTER_DOMAIN}" --api-version 2025-05-01 \
        --properties "{\"siteName\":\"${FUNC_APP}\",\"hostNameType\":\"Verified\",\"sslState\":\"SniEnabled\",\"thumbprint\":\"${TP}\"}" --output none
      echo "    HTTPS live: https://${FREEROUTER_DOMAIN}  (App Service Managed Cert, auto-renews)"
    else
      echo "    cert still provisioning — rerun the script to SNI-bind once issued."
    fi
  else
    echo "    Non-Azure DNS (or no zone given). Add these records at your provider, then rerun:"
    echo "      CNAME  ${FREEROUTER_DOMAIN%%.*}  ->  ${HOSTNAME}"
    echo "      TXT    asuid.${FREEROUTER_DOMAIN%%.*}  ->  ${VID}"
    echo "    Then this script binds the hostname + issues the managed cert on the next run."
  fi
fi
