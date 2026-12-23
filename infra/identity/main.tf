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

# The host's identity: an app registration that signs in with a certificate. The private key is created on the host and never leaves
# it; only the certificate is supplied here.
resource "azuread_application" "host" {
  display_name     = "${var.api_name}-host"
  sign_in_audience = "AzureADMyOrg"
}

resource "azuread_service_principal" "host" {
  client_id = azuread_application.host.client_id
}

resource "azuread_application_certificate" "host" {
  application_id = azuread_application.host.id
  type           = "AsymmetricX509Cert"
  value          = var.host_certificate
}

# Read on the images container, and nothing on the rest of the account but its own backups.
resource "azurerm_role_assignment" "host_images" {
  scope                = var.images_container_id
  role_definition_name = "Storage Blob Data Reader"
  principal_id         = azuread_service_principal.host.object_id
}

# Grants of identities that no longer exist. A delete lock on the storage account covers the role assignments beneath it, so they are
# only dropped from state.
removed {
  from = azurerm_role_assignment.host_images_read
  lifecycle { destroy = false }
}

removed {
  from = azurerm_role_assignment.host_edge_read
  lifecycle { destroy = false }
}

removed {
  from = azurerm_role_assignment.host_backups_write
  lifecycle { destroy = false }
}

removed {
  from = azurerm_role_assignment.host_backups_read
  lifecycle { destroy = false }
}

removed {
  from = azurerm_role_assignment.publisher_edge_write
  lifecycle { destroy = false }
}

# Offsite backup (optional). The host creates backups with the write-only role (no read, no delete: it cannot erase history) and may
# read them back, which a restore the owner starts needs; the host already holds every database in the clear, so reading its own
# backups adds no exposure. The container is versioned and expires old blobs by a lifecycle rule in the platform layer.
resource "azurerm_role_assignment" "host_backup_create" {
  count = var.backups_container_id == null ? 0 : 1
  scope = var.backups_container_id
  # The full resource id of the definition: the data source's `role_definition_id` is the bare GUID, which Azure refuses.
  role_definition_id = one(data.azurerm_role_definition.image_writer[*].id)
  principal_id       = azuread_service_principal.host.object_id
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

resource "azurerm_role_assignment" "host_backup_read" {
  count                = var.backups_container_id == null ? 0 : 1
  scope                = var.backups_container_id
  role_definition_name = "Storage Blob Data Reader"
  principal_id         = azuread_service_principal.host.object_id
}

data "azuread_client_config" "current" {}
