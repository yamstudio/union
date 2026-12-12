variable "subscription_id" {
  description = "Subscription for every platform resource. Supplied in the gitignored tfvars, never committed."
  type        = string
}

variable "location" {
  description = "Azure region."
  type        = string
}

variable "resource_group_name" {
  description = "Name of the resource group that holds every platform resource. Chosen by the owner, not derived from the codename. Supplied in the gitignored tfvars."
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9._()-]{1,89}[A-Za-z0-9_()-]$", var.resource_group_name))
    error_message = "resource_group_name must be 2 to 90 characters of letters, digits, dot, underscore, hyphen or parentheses, and must not end with a dot."
  }
}

variable "name" {
  description = "The deployment's codename, the prefix of every resource name (no hyphen: resources are <name><purpose>, identities are <name>-<purpose>). Supplied in the gitignored tfvars."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9]{1,15}$", var.name))
    error_message = "name must be 2 to 16 characters: a lowercase letter, then lowercase letters or digits."
  }
}

variable "admin_username" {
  description = "The VM's administrator account. There is no inbound SSH and no password; the account exists because the platform requires one."
  type        = string
  default     = "azureadmin"
}

variable "admin_public_key" {
  description = "SSH public key for the administrator account (the platform requires one; port 22 is closed)."
  type        = string
}

variable "vm_size" {
  description = "An Arm burstable size with 2 vCPU and 4 GiB (re-check the name, availability and price in the region first)."
  type        = string
  default     = "Standard_B2pls_v2"
}

variable "image" {
  description = "Debian stable arm64 marketplace image."
  type = object({
    publisher = string
    offer     = string
    sku       = string
    version   = string
  })
  default = {
    publisher = "debian"
    offer     = "debian-13"
    sku       = "13-arm64"
    version   = "latest"
  }
}

variable "os_disk_gb" {
  description = "OS disk size. The OS disk is disposable: it is rebuilt from this layer and converge."
  type        = number
  default     = 32
}

variable "data_disk_gb" {
  description = "Data disk size: Postgres, the apps' data directories, the host's state and the pre-migration dumps."
  type        = number
  default     = 64
}

variable "cdn_ipv4_ranges" {
  description = "The CDN's published IPv4 ranges: the only sources the network security group lets reach port 443 (D15)."
  type        = list(string)

  validation {
    condition     = length(var.cdn_ipv4_ranges) > 0 && alltrue([for r in var.cdn_ipv4_ranges : can(cidrhost(r, 0))])
    error_message = "cdn_ipv4_ranges must be a non-empty list of CIDR ranges."
  }
}

variable "image_retention_days" {
  description = "Image archives older than this are deleted from the images container."
  type        = number
  default     = 30
}

variable "backup_retention_days" {
  description = "Database backups older than this are deleted from the backups container. The cold tier bills at least 90 days, so less saves nothing."
  type        = number
  default     = 90
}

variable "issuer_account" {
  description = "Create the small public-read storage account that holds the federation signer's public key (WORKERS.md, RUNBOOK.md section 14). Off by default: nothing is created, and no part of the platform is public, until the owner asks."
  type        = bool
  default     = false
}
