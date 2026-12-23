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
  description = "Create the small public-read storage account that holds the federation signer's public key (WORKERS.md, RUNBOOK.md section 12). Off by default: nothing is created, and no part of the platform is public, until the owner asks."
  type        = bool
  default     = false
}
