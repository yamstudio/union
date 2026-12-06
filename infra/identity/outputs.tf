# Published for each app's own identity layer (which takes them in its gitignored tfvars) and for converge.
output "api_client_id" {
  description = "Client id of the union API (the audience in its GUID form)."
  value       = azuread_application.api.client_id
}

output "api_identifier_uri" {
  description = "The audience in its application id URI form."
  value       = one(azuread_application.api.identifier_uris)
}

output "api_service_principal_object_id" {
  description = "Object id an app's identity layer assigns the deploy role against."
  value       = azuread_service_principal.api.object_id
}

output "deploy_role_id" {
  description = "Id of the deploy app role."
  value       = random_uuid.deploy_role.result
}

# For the repository's `release` environment variables (PUBLISH_CLIENT_ID, PUBLISH_TENANT_ID).
output "publisher_client_id" {
  description = "Client id of the release publisher: the release environment's PUBLISH_CLIENT_ID."
  value       = azuread_application.publisher.client_id
}

output "tenant_id" {
  description = "Directory (tenant) id: the release environment's PUBLISH_TENANT_ID."
  value       = data.azuread_client_config.current.tenant_id
}

output "publisher_account_name" {
  description = "Storage account that holds the edge container: the release environment's PUBLISH_ACCOUNT."
  value       = element(split("/", var.edge_container_id), 8)
}
