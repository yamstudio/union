variable "subscription_id" {
  description = "Subscription that holds the platform resources. Supplied in the gitignored tfvars, never committed."
  type        = string
}

variable "api_name" {
  description = "The deployment's codename: the name part of the API's identifier URI (api://<name>, the audience of every deploy token) and its display name. Supplied in the gitignored tfvars."
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9._-]{1,64}$", var.api_name))
    error_message = "api_name must be 1 to 64 characters of letters, digits, dot, underscore or hyphen."
  }
}

variable "host_principal_id" {
  description = "Object id of the VM's managed identity: the platform layer's host_principal_id output."
  type        = string

  validation {
    condition     = can(regex("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", var.host_principal_id))
    error_message = "host_principal_id must be a GUID."
  }
}

variable "images_container_id" {
  description = "Resource manager id of the images container: the platform layer's images_container_id output."
  type        = string
}

variable "edge_container_id" {
  description = "Resource manager id of the container that holds the origin certificate and client CA: the platform layer's edge_container_id output."
  type        = string
}

variable "backups_container_id" {
  description = "Resource manager id of the backups container: the platform layer's backups_container_id output. Leave null to grant the host nothing there (no offsite backup)."
  type        = string
  default     = null
}

variable "image_writer_role_name" {
  description = "Name of the custom write-only role (create and overwrite blobs, no read, no delete): the platform layer's image_writer_role_name output. Needed when backups_container_id is set."
  type        = string
  default     = null
}

variable "github_repository" {
  description = "The repository whose release workflow publishes the host binaries, as <owner>/<repo>. Supplied in the gitignored tfvars."
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$", var.github_repository))
    error_message = "github_repository must look like <owner>/<repo>."
  }
}

variable "publish_environment" {
  description = "Name of the GitHub environment the release workflow's publish job runs in; the federated credential trusts only that environment."
  type        = string
  default     = "release"

  validation {
    condition     = can(regex("^[A-Za-z0-9._-]{1,64}$", var.publish_environment))
    error_message = "publish_environment must be 1 to 64 characters of letters, digits, dot, underscore or hyphen."
  }
}

variable "github_subject_repository" {
  description = "How GitHub names the repository in its OIDC subject, when it is not <owner>/<repo>: repositories that use immutable subject claims present <owner>@<owner id>/<repo>@<repo id>. Leave null to use github_repository. Supplied in the gitignored tfvars."
  type        = string
  default     = null

  validation {
    condition     = var.github_subject_repository == null || can(regex("^[A-Za-z0-9._@-]+/[A-Za-z0-9._@-]+$", coalesce(var.github_subject_repository, "x/x")))
    error_message = "github_subject_repository must look like <owner>/<repo>, each part optionally followed by @<id>."
  }
}
