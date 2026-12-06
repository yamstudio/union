terraform {
  required_version = ">= 1.13"

  required_providers {
    azuread = {
      source  = "hashicorp/azuread"
      version = "~> 3.0"
    }
    azurerm = {
      source  = "hashicorp/azurerm"
      version = "~> 5.15"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }

  # Partial configuration: the real values come from a gitignored backend.hcl (see backend.hcl.example).
  # State lives in an Entra-only blob container, authenticated with the owner's own login.
  backend "azurerm" {
    use_azuread_auth = true
  }
}

provider "azuread" {}

provider "azurerm" {
  features {}
  storage_use_azuread = true
  subscription_id     = var.subscription_id
}
