terraform {
  required_version = ">= 1.13"

  required_providers {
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
  # The first apply has no state account yet: run it with `terraform init -backend=false` semantics (local state), then
  # `terraform init -migrate-state -backend-config=backend.hcl` once the storage account exists.
  backend "azurerm" {
    use_azuread_auth = true
  }
}

provider "azurerm" {
  features {}
  storage_use_azuread = true
  subscription_id     = var.subscription_id
}
