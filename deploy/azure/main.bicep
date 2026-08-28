// freerouter — Azure Functions Flex Consumption (FC1) deployment.
//
// INHERITED VERBATIM (shape) from forge's proven FC1 config
// (forge/infra/main.bicep) per docs/design/serverless-hosting.md — the load-bearing
// choices that make streaming + scale-to-zero work on Azure Functions:
//
//   - Plan = Flex Consumption (FC1), Linux. Classic Y1 buffers the whole custom-
//     handler response and returns 501 on streaming; FC1 is the layer that permits
//     unbuffered streaming at all (serverless-hosting.md §2).
//   - runtime { name: 'custom', version: '1.0' } — Go custom handler (the freerouter
//     binary + host.json with enableProxyingHttpRequest:true).
//   - scaleAndConcurrency with NO alwaysReady block — the app scales to zero when
//     idle (zero-idle-cost; near-free to operate a marketplace).
//   - Deploy from a blob container via user-assigned managed identity — FC1 forbids
//     WEBSITE_RUN_FROM_PACKAGE / WEBSITE_CONTENT* / linuxFxVersion.
//
// DIVERGENCE FROM forge's template (deliberate): this FC1 template provisions NO
// metering/ledger/tenant tables. forge's bicep creates a dozen Forge* Table Storage
// tables (ForgeAPIKeys, ForgeBalances, ForgeReservations, …); NONE of them appear here.
// freerouter's metering state lives in the in-repo metering/ library's config-selected
// durable backend (SQLite file / Postgres / Azure Table Storage, via
// FREEROUTER_METER_BACKEND + DSN), which the operator points at their chosen store — it is
// not baked into this template. The only storage here is what the FC1 host itself
// requires (AzureWebJobsStorage runtime metadata + the deployment blob container).
//
// A LIVE deploy is operator-reserved. This template is build/lint-verified only.

targetScope = 'resourceGroup'

@description('Short name for this freerouter instance (e.g. prod, staging). Used in resource names.')
param instanceName string

@description('Azure region for all resources.')
param location string = resourceGroup().location

@description('Deployment profile: operated-marketplace (durable store, open self-serve signup — the default for a real Azure instance) or personal-gateway (signup closed).')
@allowed([
  'operated-marketplace'
  'personal-gateway'
  'reseller-root'
])
param profile string = 'operated-marketplace'

@description('Log level for the freerouter binary.')
@allowed(['debug', 'info', 'warn', 'error'])
param logLevel string = 'info'

// Operator-supplied app settings merged into the function app — provider keys (DEEPINFRA_API_KEY,
// …), cloud config (AWS_REGION, BEDROCK_ROLE_ARN, …), Polar creds, etc. Kept in the DECLARATIVE
// template so they survive Flex Consumption's config reconciliation (imperative `appsettings set`
// / ARM REST config PUTs do NOT persist across cold-start/redeploy — freerouter's live instance
// lost its DeepInfra key repeatedly until they moved here). Empty by default so the OSS core ships
// operator-agnostic; the private overlay passes real values at deploy time (never committed).
@description('Extra app settings (provider keys, cloud config) merged into the function app; supplied by the operator overlay at deploy time.')
@secure()
param additionalAppSettings object = {}

// ---------------------------------------------------------------------------
// User-assigned managed identity — used for blob deployment auth on FC1.
// ---------------------------------------------------------------------------

resource identity 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' = {
  name: 'uai-freerouter-${instanceName}'
  location: location
}

// ---------------------------------------------------------------------------
// Storage account — required by the FC1 host for runtime metadata
// (AzureWebJobsStorage) and as the deployment blob container source.
// NOTE: this template creates NO application/metering tables — the meter's durable
// store is config-selected (FREEROUTER_METER_BACKEND + DSN), not provisioned here.
// ---------------------------------------------------------------------------

resource storageAccount 'Microsoft.Storage/storageAccounts@2023-01-01' = {
  name: 'stfreerouter${instanceName}'
  location: location
  sku: { name: 'Standard_LRS' }
  kind: 'StorageV2'
  properties: {
    accessTier: 'Hot'
    allowBlobPublicAccess: false
    minimumTlsVersion: 'TLS1_2'
    supportsHttpsTrafficOnly: true
  }
}

resource blobService 'Microsoft.Storage/storageAccounts/blobServices@2023-01-01' = {
  parent: storageAccount
  name: 'default'
}

// Flex Consumption deploys from a blob container (UserAssignedIdentity auth),
// NOT WEBSITE_RUN_FROM_PACKAGE (forbidden on FC1).
resource flexDeploymentContainer 'Microsoft.Storage/storageAccounts/blobServices/containers@2023-01-01' = {
  parent: blobService
  name: 'freerouter-flex-deploy'
  properties: {
    publicAccess: 'None'
  }
}

// Grant the managed identity Storage Blob Data Contributor on the deploy container
// (required for Flex's UserAssignedIdentity deploy auth).
var storageBlobDataContributorRoleId = 'ba92f5b4-2d11-453d-a403-e96b0029c9fe'

resource flexBlobRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  name: guid(flexDeploymentContainer.id, identity.id, storageBlobDataContributorRoleId)
  scope: flexDeploymentContainer
  properties: {
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', storageBlobDataContributorRoleId)
    principalId: identity.properties.principalId
    principalType: 'ServicePrincipal'
  }
}

// ---------------------------------------------------------------------------
// Key Vault — the durable home for provider keys + payment secrets. The function
// app reads them via Key Vault REFERENCES (an app setting whose value is
// `@Microsoft.KeyVault(SecretUri=…)`, resolved with the user-assigned identity),
// so a secret NEVER lives in this template, in plain app settings, or in any
// operator's shell — and because the reference is declared in the template it
// survives Flex Consumption's config reconciliation (imperative sets do not).
// Secret VALUES are written out-of-band, once (`az keyvault secret set`), never on
// a redeploy. RBAC authorization (not access policies) so the MI role below grants read.
// ---------------------------------------------------------------------------

resource keyVault 'Microsoft.KeyVault/vaults@2023-07-01' = {
  name: 'kv-freerouter-${instanceName}'
  location: location
  properties: {
    tenantId: subscription().tenantId
    sku: { family: 'A', name: 'standard' }
    enableRbacAuthorization: true
    enableSoftDelete: true
    softDeleteRetentionInDays: 7
  }
}

// Key Vault Secrets User — lets the function app's identity READ secret values (for the
// @Microsoft.KeyVault references), nothing more.
var keyVaultSecretsUserRoleId = '4633458b-17de-408a-b874-0445c86b69e6'

resource kvSecretsUserRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  name: guid(keyVault.id, identity.id, keyVaultSecretsUserRoleId)
  scope: keyVault
  properties: {
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', keyVaultSecretsUserRoleId)
    principalId: identity.properties.principalId
    principalType: 'ServicePrincipal'
  }
}

// ---------------------------------------------------------------------------
// App Service Plan — Flex Consumption (FC1, Linux). This is the plan choice
// that makes SSE streaming work at all on Azure Functions (Y1 buffers → 501).
// ---------------------------------------------------------------------------

resource flexHostingPlan 'Microsoft.Web/serverfarms@2023-12-01' = {
  name: 'asp-freerouter-flex-${instanceName}'
  location: location
  sku: {
    name: 'FC1'
    tier: 'FlexConsumption'
  }
  kind: 'functionapp,linux'
  properties: {
    reserved: true // Linux
  }
}

// ---------------------------------------------------------------------------
// Function App — freerouter gateway on Flex Consumption (Go custom handler).
// ---------------------------------------------------------------------------

resource functionAppFlex 'Microsoft.Web/sites@2023-12-01' = {
  name: 'freerouter-flex-${instanceName}'
  location: location
  kind: 'functionapp,linux'
  identity: {
    type: 'UserAssigned'
    userAssignedIdentities: {
      '${identity.id}': {}
    }
  }
  properties: {
    serverFarmId: flexHostingPlan.id
    httpsOnly: true
    // Resolve @Microsoft.KeyVault app-setting references with the user-assigned identity (the
    // same one that reads the deploy blob), so provider keys come from Key Vault, not plain config.
    keyVaultReferenceIdentity: identity.id
    functionAppConfig: {
      deployment: {
        storage: {
          type: 'blobContainer'
          value: '${storageAccount.properties.primaryEndpoints.blob}${flexDeploymentContainer.name}'
          authentication: {
            type: 'UserAssignedIdentity'
            userAssignedIdentityResourceId: identity.id
          }
        }
      }
      runtime: {
        name: 'custom'
        version: '1.0'
      }
      scaleAndConcurrency: {
        // 512MB is deliberate: freerouter is a byte-shuffling proxy (parse,
        // route, stream) — not compute-bound. Bump instanceMemoryMB before
        // reaching for alwaysReady.
        instanceMemoryMB: 512
        maximumInstanceCount: 40
        // Deliberately NO alwaysReady block — this app must scale to zero when
        // idle (zero-idle-cost is the point). Add alwaysReady only if a real
        // human-facing latency requirement later proves cold starts hurt.
      }
    }
    siteConfig: {
      // Flex Consumption: do NOT set WEBSITE_RUN_FROM_PACKAGE, any WEBSITE_CONTENT*
      // setting, or linuxFxVersion. Deployment storage/runtime are set via
      // functionAppConfig above instead.
      // Baseline settings the template owns, PLUS the operator's additionalAppSettings (provider
      // keys / cloud config) mapped from the object param. Declaring them here is what makes them
      // durable — Flex reconciles appSettings back to this set on cold-start/redeploy.
      appSettings: concat([
        // FC1 REQUIRES AzureWebJobsStorage for host/runtime metadata (function
        // indexing, triggers) — separate from the deployment blob container above.
        { name: 'AzureWebJobsStorage', value: 'DefaultEndpointsProtocol=https;AccountName=${storageAccount.name};EndpointSuffix=${environment().suffixes.storage};AccountKey=${storageAccount.listKeys().keys[0].value}' }
        { name: 'AZURE_CLIENT_ID', value: identity.properties.clientId }
        { name: 'FREEROUTER_LOG_LEVEL', value: logLevel }
        // Deployment profile: operated-marketplace seeds open self-serve signup (a real Azure
        // instance is a marketplace). personal-gateway closes signup. FREEROUTER_SIGNUP still overrides.
        { name: 'FREEROUTER_PROFILE', value: profile }
        // SPA bundle ships inside the deploy package next to the binary (deploy.sh stages
        // web/dist as dist/). A relative value resolves against the executable's own dir, so
        // the custom handler serves the marketplace UI regardless of the FC1 mount path.
        { name: 'FREEROUTER_DIST_DIR', value: 'dist' }
        // DURABLE metering is MANDATORY on serverless. The function scales to zero and recycles
        // instances, and the deploy-package mount is read-only — so the ledger must NOT live
        // in-process (serverless-hosting.md §3: "nothing durable lives in-process; per-request
        // state is externalized to Azure Storage"). Use the metering library's Azure Table Storage
        // backend (metering/internal/store/table — scale-to-zero-safe server ETags, no-op Close),
        // the same durable model forge runs on FC1. Reuses the provisioned storage account's
        // connection string; tables auto-create on first open. Drives BOTH the meter ledger AND the
        // product/prefs store (gateway opens prefstore over the same backend+DSN).
        { name: 'FREEROUTER_METER_BACKEND', value: 'tablestorage' }
        { name: 'FREEROUTER_METER_DSN', value: 'DefaultEndpointsProtocol=https;AccountName=${storageAccount.name};EndpointSuffix=${environment().suffixes.storage};AccountKey=${storageAccount.listKeys().keys[0].value}' }
      ], map(items(additionalAppSettings), s => { name: s.key, value: string(s.value) }))
    }
  }
}

// ---------------------------------------------------------------------------
// Outputs
// ---------------------------------------------------------------------------

output managedIdentityClientId string = identity.properties.clientId
output storageAccountName string = storageAccount.name
output functionAppHostname string = functionAppFlex.properties.defaultHostName
// The Key Vault that holds provider keys / payment secrets. Set values with
//   az keyvault secret set --vault-name <keyVaultName> --name <secret> --value <…>
// and reference them from additionalAppSettings as @Microsoft.KeyVault(SecretUri=<keyVaultUri>secrets/<secret>/).
output keyVaultName string = keyVault.name
output keyVaultUri string = keyVault.properties.vaultUri
