# Bedrock via Azure OIDC (capability)

freerouter can serve Amazon Bedrock models with **no stored AWS keys**: the Azure Function App's
managed identity mints a JWT and AWS `sts:AssumeRoleWithWebIdentity` exchanges it for temporary
credentials. The runtime is `internal/adapter/bedrock/` (`oidc.go` does the exchange); this
directory holds only an operator-agnostic IAM **template**.

This is OSS core — it carries **no operator's account, identity, or role values**. Your concrete
Terraform (with your account id, MI GUIDs, and role ARNs) belongs in your own private deployment
overlay, never here.

## Wire it (any operator)

1. **Azure**: give the Function App a user-assigned managed identity; set app setting
   `AZURE_CLIENT_ID` to its clientId. (No Azure federated-credential resource — the trust is
   one-directional: AWS trusts the Azure-issued token.)
2. **AWS**: create the role. Copy `bedrock-role.tf.example` into your private infra, fill the
   variables (`azure_tenant_id`, `azure_managed_identity_client_id` = the MI clientId,
   `azure_managed_identity_principal_id` = the MI principalId, optional `relay_role_arn`), and
   apply from a state you own. Note: AWS matches the trust `:aud` condition against the Azure v2.0
   token's `azp` claim, which is the MI **clientId**.
3. **Function App settings**: `AWS_REGION`, `BEDROCK_ROLE_ARN` (the role's ARN), and — only if your
   account relays for Bedrock quota — `BEDROCK_RELAY_ROLE_ARN`.

The gateway auto-selects the web-identity path when `AZURE_CLIENT_ID` is present
(`internal/gateway/gateway.go` `registerBedrock`); otherwise it falls back to the default AWS
credential chain (local dev, static keys, or an instance profile). Once the role exists and the
settings are set, the Bedrock models appear in `GET /v1/models` and route like any other provider.
