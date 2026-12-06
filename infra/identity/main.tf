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

  # idtyp is an optional claim: ask for it so an app token says so. The deploy service also accepts a token that lacks it (the role
  # is only ever issued to app identities), so this is belt and braces, not a dependency.
  optional_claims {
    access_token {
      name = "idtyp"
    }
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

# Offsite backup (optional). The host creates backups with the write-only role (no read, no delete: it cannot erase history) and may
# read them back, which a restore the owner starts needs; the host already holds every database in the clear, so reading its own
# backups adds no exposure. The container is versioned and expires old blobs by a lifecycle rule in the platform layer.
resource "azurerm_role_assignment" "host_backups_write" {
  count = var.backups_container_id == null ? 0 : 1
  scope = var.backups_container_id
  # The full resource id of the definition: the data source's `role_definition_id` is the bare GUID, which Azure refuses.
  role_definition_id = one(data.azurerm_role_definition.image_writer[*].id)
  principal_id       = var.host_principal_id
  lifecycle {
    precondition {
      condition     = var.image_writer_role_name != null
      error_message = "image_writer_role_name is required with backups_container_id."
    }
  }
}

data "azurerm_role_definition" "image_writer" {
  count = var.backups_container_id == null || var.image_writer_role_name == null ? 0 : 1
  name  = var.image_writer_role_name
  scope = var.backups_container_id
}

resource "azurerm_role_assignment" "host_backups_read" {
  count                = var.backups_container_id == null ? 0 : 1
  scope                = var.backups_container_id
  role_definition_name = "Storage Blob Data Reader"
  principal_id         = var.host_principal_id
}

# The release publisher: the identity behind the release workflow's `publish` job. It trusts one GitHub environment of one repository
# (the environment's required reviewer is the human gate) and can write blobs in the edge container and nowhere else. It holds no
# secret: GitHub's OIDC token is exchanged for an Entra token. It is not an app's deploy identity and is not granted the deploy role.
resource "azuread_application" "publisher" {
  display_name     = "${var.api_name}-publish"
  sign_in_audience = "AzureADMyOrg"
}

resource "azuread_service_principal" "publisher" {
  client_id = azuread_application.publisher.client_id
}

resource "azuread_application_federated_identity_credential" "publisher" {
  application_id = azuread_application.publisher.id
  display_name   = "github-${var.publish_environment}"
  description    = "The release workflow's publish job, in the ${var.publish_environment} environment."
  audiences      = ["api://AzureADTokenExchange"]
  issuer         = "https://token.actions.githubusercontent.com"
  subject        = "repo:${coalesce(var.github_subject_repository, var.github_repository)}:environment:${var.publish_environment}"
}

# Contributor on the edge container, limited by a condition to blobs under bin/: the publisher cannot overwrite or delete the origin
# certificate or the client CA. (Reads and listings are not conditioned.)
locals {
  blob_actions = "Microsoft.Storage/storageAccounts/blobServices/containers/blobs"
}

resource "azurerm_role_assignment" "publisher_edge_write" {
  scope                = var.edge_container_id
  role_definition_name = "Storage Blob Data Contributor"
  principal_id         = azuread_service_principal.publisher.object_id
  condition_version    = "2.0"
  condition            = "((!(ActionMatches{'${local.blob_actions}/write'}) AND !(ActionMatches{'${local.blob_actions}/add/action'}) AND !(ActionMatches{'${local.blob_actions}/delete'})) OR @Resource[${local.blob_actions}:path] StringStartsWith 'bin/')"
}

data "azuread_client_config" "current" {}
