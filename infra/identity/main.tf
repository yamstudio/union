# The union API: the audience of every deploy token. Each app grants its own deploy identity the `deploy` role from its own identity
# layer; nothing here lists an app (self-onboarding). The registry is Entra's role assignments.

resource "random_uuid" "deploy_role" {}

resource "azuread_application" "api" {
  display_name     = var.api_name
  identifier_uris  = ["api://${var.api_name}"]
  sign_in_audience = "AzureADMyOrg" # single tenant

  api {
    # Tokens are v2.0: the deploy service checks the v2.0 issuer.
    requested_access_token_version = 2
  }

  app_role {
    id                   = random_uuid.deploy_role.result
    allowed_member_types = ["Application"] # app-only callers, never users
    description          = "Deploy images into the caller's own namespace."
    display_name         = "deploy"
    enabled              = true
    value                = "deploy"
  }
}

resource "azuread_service_principal" "api" {
  client_id = azuread_application.api.client_id

  # Entra refuses to issue a token to an identity that has not been granted the role.
  app_role_assignment_required = true
}

# The host's identity: read on the images container and on the edge material, and nothing else.
resource "azurerm_role_assignment" "host_images_read" {
  scope                = var.images_container_id
  role_definition_name = "Storage Blob Data Reader"
  principal_id         = var.host_principal_id
}

resource "azurerm_role_assignment" "host_edge_read" {
  scope                = var.edge_container_id
  role_definition_name = "Storage Blob Data Reader"
  principal_id         = var.host_principal_id
}
