resource "azurerm_resource_group" "main" {
  name     = "${var.name}-platform"
  location = var.location
}

# ---- network -----------------------------------------------------------------------------------------------------------------

resource "azurerm_virtual_network" "main" {
  name                = "${var.name}-vnet"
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
  name                = "${var.name}-nsg"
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
  name                = "${var.name}-ip"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  allocation_method   = "Static"
  sku                 = "Standard"
}

resource "azurerm_network_interface" "main" {
  name                = "${var.name}-nic"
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
  name                            = "${var.name}-host"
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
  name                 = "${var.name}-data"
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

resource "random_string" "storage_suffix" {
  length  = 6
  upper   = false
  special = false
}

# Entra-only: no account keys, no shared access signatures, no public blobs.
resource "azurerm_storage_account" "main" {
  name                            = "${substr(replace(var.name, "-", ""), 0, 16)}${random_string.storage_suffix.result}"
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

resource "azurerm_storage_container" "images" {
  name                  = "images"
  storage_account_id    = azurerm_storage_account.main.id
  container_access_type = "private"
}

# The origin certificate and the per-zone client CA, public material the owner places once (D15).
resource "azurerm_storage_container" "edge" {
  name                  = "edge"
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
}

# ---- restore points ----------------------------------------------------------------------------------------------------------
# Scheduled incremental snapshots of the data disk, managed by Azure outside the VM: no snapshot credential on the host. They are
# crash-consistent restore points, not backups (same region, same subscription). Full backup is deferred (D3).

resource "azurerm_data_protection_backup_vault" "main" {
  name                = "${var.name}-vault"
  location            = azurerm_resource_group.main.location
  resource_group_name = azurerm_resource_group.main.name
  datastore_type      = "VaultStore"
  redundancy          = "LocallyRedundant"

  identity {
    type = "SystemAssigned"
  }
}

resource "azurerm_role_assignment" "vault_snapshot_contributor" {
  scope                = azurerm_resource_group.main.id
  role_definition_name = "Disk Snapshot Contributor"
  principal_id         = azurerm_data_protection_backup_vault.main.identity[0].principal_id
}

resource "azurerm_role_assignment" "vault_disk_reader" {
  scope                = azurerm_managed_disk.data.id
  role_definition_name = "Disk Backup Reader"
  principal_id         = azurerm_data_protection_backup_vault.main.identity[0].principal_id
}

resource "azurerm_data_protection_backup_policy_disk" "data" {
  name                            = "${var.name}-data-snapshots"
  vault_id                        = azurerm_data_protection_backup_vault.main.id
  backup_repeating_time_intervals = [var.snapshot_schedule]
  default_retention_duration      = var.snapshot_retention
}

resource "azurerm_data_protection_backup_instance_disk" "data" {
  name                         = "${var.name}-data"
  location                     = azurerm_resource_group.main.location
  vault_id                     = azurerm_data_protection_backup_vault.main.id
  disk_id                      = azurerm_managed_disk.data.id
  snapshot_resource_group_name = azurerm_resource_group.main.name
  backup_policy_id             = azurerm_data_protection_backup_policy_disk.data.id

  depends_on = [
    azurerm_role_assignment.vault_snapshot_contributor,
    azurerm_role_assignment.vault_disk_reader,
  ]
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
