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

variable "host_certificate" {
  description = "The host's certificate, PEM (public). The host creates it beside its private key: /etc/union/identity.crt."
  type        = string
  validation {
    condition     = can(regex("^-----BEGIN CERTIFICATE-----", var.host_certificate))
    error_message = "host_certificate must be a PEM certificate, never a private key."
  }
}

variable "images_container_id" {
  description = "Resource manager id of the images container: the platform layer's images_container_id output."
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
