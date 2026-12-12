resource "azurerm_resource_group" "main" {
  name     = var.resource_group_name
  location = var.location
}

# ---- network -----------------------------------------------------------------------------------------------------------------

resource "azurerm_virtual_network" "main" {
  name                = "${var.name}vnet"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  address_space       = ["10.20.0.0/24"]
}

resource "azurerm_subnet" "main" {
  name                 = "host"
  resource_group_name  = azurerm_resource_group.main.name
  virtual_network_name = azurerm_virtual_network.main.name
  address_prefixes     = ["10.20.0.0/27"]
}

# Only the CDN's ranges reach 443, and nothing else is allowed in (no SSH). mTLS at the edge is the strong layer (D15).
resource "azurerm_network_security_group" "main" {
  name                = "${var.name}nsg"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name

  security_rule {
    name                       = "allow-cdn-https"
    priority                   = 100
    direction                  = "Inbound"
    access                     = "Allow"
    protocol                   = "Tcp"
    source_port_range          = "*"
    destination_port_range     = "443"
    source_address_prefixes    = var.cdn_ipv4_ranges
    destination_address_prefix = "*"
  }

  security_rule {
    name                       = "deny-all-inbound"
    priority                   = 4000
    direction                  = "Inbound"
    access                     = "Deny"
    protocol                   = "*"
    source_port_range          = "*"
    destination_port_range     = "*"
    source_address_prefix      = "*"
    destination_address_prefix = "*"
  }
}

resource "azurerm_subnet_network_security_group_association" "main" {
  subnet_id                 = azurerm_subnet.main.id
  network_security_group_id = azurerm_network_security_group.main.id
}

resource "azurerm_public_ip" "main" {
  name                = "${var.name}ip"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  allocation_method   = "Static"
  sku                 = "Standard"
}

resource "azurerm_network_interface" "main" {
  name                = "${var.name}nic"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name

  ip_configuration {
    name                          = "primary"
    subnet_id                     = azurerm_subnet.main.id
    private_ip_address_allocation = "Dynamic"
    public_ip_address_id          = azurerm_public_ip.main.id
  }
}

# ---- the host ----------------------------------------------------------------------------------------------------------------

resource "azurerm_linux_virtual_machine" "main" {
  name                            = "${var.name}host"
  location                        = azurerm_resource_group.main.location
  resource_group_name             = azurerm_resource_group.main.name
  size                            = var.vm_size
  admin_username                  = var.admin_username
  disable_password_authentication = true
  network_interface_ids           = [azurerm_network_interface.main.id]

  admin_ssh_key {
    username   = var.admin_username
    public_key = var.admin_public_key
  }

  # The host's identity: read on the images container and the edge material (granted by the identity layer), nothing else.
  identity {
    type = "SystemAssigned"
  }

  os_disk {
    caching              = "ReadWrite"
    storage_account_type = "StandardSSD_LRS"
    disk_size_gb         = var.os_disk_gb
  }

  source_image_reference {
    publisher = var.image.publisher
    offer     = var.image.offer
    sku       = var.image.sku
    version   = var.image.version
  }

  # Managed boot diagnostics give the serial console, the break-glass path (no inbound SSH).
  boot_diagnostics {}
}

# The data disk holds everything that must survive a rebuild of the VM.
resource "azurerm_managed_disk" "data" {
  name                 = "${var.name}data"
  location             = azurerm_resource_group.main.location
  resource_group_name  = azurerm_resource_group.main.name
  storage_account_type = "StandardSSD_LRS"
  create_option        = "Empty"
  disk_size_gb         = var.data_disk_gb

  lifecycle {
    prevent_destroy = true
  }
}

resource "azurerm_virtual_machine_data_disk_attachment" "data" {
  managed_disk_id    = azurerm_managed_disk.data.id
  virtual_machine_id = azurerm_linux_virtual_machine.main.id
  lun                = 0
  caching            = "None"
}

# ---- storage -----------------------------------------------------------------------------------------------------------------

# Entra-only: no account keys, no shared access signatures, no public blobs.
resource "azurerm_storage_account" "main" {
  name                            = "${var.name}stg"
  location                        = azurerm_resource_group.main.location
  resource_group_name             = azurerm_resource_group.main.name
  account_tier                    = "Standard"
  account_replication_type        = "LRS"
  min_tls_version                 = "TLS1_2"
  https_traffic_only_enabled      = true
  shared_access_key_enabled       = false
  default_to_oauth_authentication = true
  allow_nested_items_to_be_public = false

  blob_properties {
    versioning_enabled = true
    delete_retention_policy {
      days = 14
    }
    container_delete_retention_policy {
      days = 14
    }
  }

  lifecycle {
    prevent_destroy = true
  }
}

# The federation signer's public key (WORKERS.md). Entra fetches it without signing in, so this is the one public thing, and it is a
# separate account so the main one stays closed. Only the owner writes here: nothing in this layer or the identity layer grants the
# host's identity a role on it (tests/issuer-account.test.zsh checks), because whoever can change the key list decides which key Entra
# trusts. The owner writes with their own login and a role for the duration (RUNBOOK.md, sections 7 and 14).
resource "azurerm_storage_account" "issuer" {
  count = var.issuer_account ? 1 : 0

  name                            = "${var.name}pub"
  location                        = azurerm_resource_group.main.location
  resource_group_name             = azurerm_resource_group.main.name
  account_tier                    = "Standard"
  account_replication_type        = "LRS"
  min_tls_version                 = "TLS1_2"
  https_traffic_only_enabled      = true
  shared_access_key_enabled       = false
  default_to_oauth_authentication = true
  allow_nested_items_to_be_public = true

  blob_properties {
    versioning_enabled = true
  }

  lifecycle {
    prevent_destroy = true
  }
}

resource "azurerm_storage_container" "issuer" {
  count = var.issuer_account ? 1 : 0

  name                  = "issuer"
  storage_account_id    = azurerm_storage_account.issuer[0].id
  container_access_type = "blob"
}

resource "azurerm_management_lock" "issuer" {
  count = var.issuer_account ? 1 : 0

  name       = "no-delete"
  scope      = azurerm_storage_account.issuer[0].id
  lock_level = "CanNotDelete"
  notes      = "The issuer URL is in every opted-in app's federated credential and cannot change."
}

resource "azurerm_storage_container" "images" {
  name                  = "images"
  storage_account_id    = azurerm_storage_account.main.id
  container_access_type = "private"
}

# What an app's deploy identity may do in the images container: create and overwrite blobs, and nothing else (no delete, no read, no
# listing). There is no built-in role of that shape. Each app's own identity layer assigns it on the images container with a path
# condition limiting it to the app's own prefix, so a condition written wrong still cannot grant a right this role never had.
# Nothing here names an app.
resource "azurerm_role_definition" "image_writer" {
  name        = "${var.name}-image-writer"
  scope       = azurerm_resource_group.main.id
  description = "Create and overwrite blobs. No delete, no read, no listing. Assign with a path condition."

  permissions {
    actions = []
    data_actions = [
      "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/write",
      "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/add/action",
    ]
  }

  assignable_scopes = [azurerm_storage_account.main.id]
}

# The origin certificate and the per-zone client CA, public material the owner places once (D15).
resource "azurerm_storage_container" "edge" {
  name                  = "edge"
  storage_account_id    = azurerm_storage_account.main.id
  container_access_type = "private"
}

# Offsite copies of every app database, written by the host (no delete; it only ever creates) and read back only by a restore the owner
# starts. Versioning and the retention rule below keep history; the host identity's grants are assigned in the identity layer.
resource "azurerm_storage_container" "backups" {
  name                  = "backups"
  storage_account_id    = azurerm_storage_account.main.id
  container_access_type = "private"
}

resource "azurerm_storage_container" "state_identity" {
  name                  = "tfstate-identity"
  storage_account_id    = azurerm_storage_account.main.id
  container_access_type = "private"
}

resource "azurerm_storage_container" "state_platform" {
  name                  = "tfstate-platform"
  storage_account_id    = azurerm_storage_account.main.id
  container_access_type = "private"
}

# The owner's own login reads and writes the Terraform state: a data-plane right that subscription ownership does not include. It is
# limited to the two state containers, so the owner's login has no standing access to the images or the edge material.
data "azurerm_client_config" "current" {}

resource "azurerm_role_assignment" "operator_state" {
  for_each = {
    platform = azurerm_storage_container.state_platform.id
    identity = azurerm_storage_container.state_identity.id
  }

  scope                = each.value
  role_definition_name = "Storage Blob Data Contributor"
  principal_id         = data.azurerm_client_config.current.object_id
}

# Old image archives expire. The host keeps images in its own stores, but a rebuilt host fetches the current and previous archive of each
# app from here again, so the retention must exceed the longest gap between deployments of any app (DESIGN.md, R18).
resource "azurerm_storage_management_policy" "images" {
  storage_account_id = azurerm_storage_account.main.id

  rule {
    name    = "expire-images"
    enabled = true
    filters {
      prefix_match = ["images/"]
      blob_types   = ["blockBlob"]
    }
    actions {
      base_blob {
        delete_after_days_since_modification_greater_than = var.image_retention_days
      }
      version {
        delete_after_days_since_creation = var.image_retention_days
      }
    }
  }

  # Backups move to the cold tier (rarely read, still readable at once) and expire after their retention, counted from creation (the
  # daily ones replace them). A storage account has one policy, so this is a second rule of the same resource.
  rule {
    name    = "expire-backups"
    enabled = true
    filters {
      prefix_match = ["backups/"]
      blob_types   = ["blockBlob"]
    }
    actions {
      base_blob {
        tier_to_cold_after_days_since_modification_greater_than = 0
        delete_after_days_since_modification_greater_than       = var.backup_retention_days
      }
      version {
        delete_after_days_since_creation = var.backup_retention_days
      }
    }
  }
}

# ---- delete locks ------------------------------------------------------------------------------------------------------------
# Deleting any of these is a deliberate owner step: remove the lock first.

resource "azurerm_management_lock" "data_disk" {
  name       = "no-delete"
  scope      = azurerm_managed_disk.data.id
  lock_level = "CanNotDelete"
  notes      = "Holds Postgres and every app's data."
}

resource "azurerm_management_lock" "storage" {
  name       = "no-delete"
  scope      = azurerm_storage_account.main.id
  lock_level = "CanNotDelete"
  notes      = "Holds the Terraform state, the images and the edge material."
}

resource "azurerm_management_lock" "vm" {
  name       = "no-delete"
  scope      = azurerm_linux_virtual_machine.main.id
  lock_level = "CanNotDelete"
  notes      = "The host."
}
