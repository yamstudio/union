# Published for the identity layer's tfvars and for converge (images_url, edge_url). They name real resources, so they stay in the
# owner's tfvars and GitHub environment secrets and never in a tracked file.
output "host_principal_id" {
  description = "Object id of the VM's managed identity."
  value       = azurerm_linux_virtual_machine.main.identity[0].principal_id
}

output "images_container_id" {
  description = "Resource manager id of the images container (for the identity layer's host grant and each app's path-conditioned grant)."
  value       = azurerm_storage_container.images.id
}

output "edge_container_id" {
  description = "Resource manager id of the edge material container."
  value       = azurerm_storage_container.edge.id
}

output "backups_container_id" {
  description = "Resource manager id of the backups container: an input of the identity layer (the host's write and read grants)."
  value       = azurerm_storage_container.backups.id
}

output "backups_url" {
  description = "https URL of the backups container: passed to converge as UNION_BACKUPS_URL to turn on offsite backup."
  value       = "${trimsuffix(azurerm_storage_account.main.primary_blob_endpoint, "/")}/${azurerm_storage_container.backups.name}"
}

output "images_url" {
  description = "https URL of the images container (converge: UNION_IMAGES_URL)."
  value       = "${trimsuffix(azurerm_storage_account.main.primary_blob_endpoint, "/")}/${azurerm_storage_container.images.name}"
}

output "edge_url" {
  description = "https URL of the edge material container (converge: UNION_EDGE_BLOB_URL)."
  value       = "${trimsuffix(azurerm_storage_account.main.primary_blob_endpoint, "/")}/${azurerm_storage_container.edge.name}"
}

output "public_ip_address" {
  description = "The static address the CDN's wildcard record points at."
  value       = azurerm_public_ip.main.ip_address
}

output "vm_id" {
  description = "Resource id of the VM (scope for a run-command role, D2)."
  value       = azurerm_linux_virtual_machine.main.id
}

output "image_writer_role_name" {
  description = "Name of the custom role an app's deploy identity gets on the images container, with a path condition (the app's own identity layer takes it in its tfvars)."
  value       = azurerm_role_definition.image_writer.name
}

output "issuer_container_id" {
  description = "Resource manager id of the public issuer container, if created: the owner's own login needs a write role here to publish the key list. No role is given to the host."
  value       = one(azurerm_storage_container.issuer[*].id)
}

output "issuer_url" {
  description = "The issuer URL if the issuer account is created: https URL of the public container, no trailing slash. It goes into converge as UNION_SIGNER_ISSUER and into each opted-in app's federated credential, and cannot change afterwards."
  value       = var.issuer_account ? "${trimsuffix(azurerm_storage_account.issuer[0].primary_blob_endpoint, "/")}/${azurerm_storage_container.issuer[0].name}" : null
}
