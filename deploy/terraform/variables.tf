variable "release_name" {
  description = "Helm release name. Resource names start with it, for example corectx-agent."
  type        = string
  default     = "corectx"
}

variable "namespace" {
  description = "Namespace for the release."
  type        = string
  default     = "corectx"
}

variable "create_namespace" {
  description = "Create the namespace if it does not exist."
  type        = bool
  default     = true
}

variable "image_repository" {
  description = "Image that contains corectx, gdb, and dlv."
  type        = string
  default     = "ghcr.io/benkelly/corectx"
}

variable "image_tag" {
  description = "Image tag. Empty means the chart's appVersion."
  type        = string
  default     = ""
}

variable "s3_endpoint" {
  description = "Host and port of the S3 store, without a scheme."
  type        = string
}

variable "s3_bucket" {
  description = "Bucket for crashes. The agent creates it if it is missing."
  type        = string
  default     = "corectx"
}

variable "s3_secure" {
  description = "Use HTTPS for S3."
  type        = bool
  default     = true
}

variable "s3_existing_secret" {
  description = "Secret in the namespace, with the keys access-key and secret-key."
  type        = string
  default     = "corectx-s3"
}

variable "log_format" {
  description = "json or text."
  type        = string
  default     = "json"
  validation {
    condition     = contains(["json", "text"], var.log_format)
    error_message = "log_format must be json or text."
  }
}

variable "otel_endpoint" {
  description = "OTLP/HTTP endpoint for crash events, for example http://otel-collector.observability:4318. Empty turns OTLP off."
  type        = string
  default     = ""
}

variable "mcp_existing_secret" {
  description = "Secret in the namespace, with the key token, for the MCP bearer token. Empty means no token."
  type        = string
  default     = ""
}

variable "live_enabled" {
  description = "Install the InspectRequest resource, its admission policy, and the requester and approver roles."
  type        = bool
  default     = false
}

variable "live_bucket" {
  description = "A separate bucket for live results, with its own keys. Set it with live_s3_existing_secret, or leave both empty."
  type        = string
  default     = ""
}

variable "live_s3_existing_secret" {
  description = "Secret with the write, read, and delete keys of live_bucket."
  type        = string
  default     = ""
}

variable "live_allow_core" {
  description = "Allow cores of running processes. It needs live_bucket."
  type        = bool
  default     = false
}

variable "live_keep_cores" {
  description = "With live_bucket, the controller deletes a live result this long after its request."
  type        = string
  default     = "24h"
}

variable "live_max_core_size" {
  description = "The data of a core: the resident size plus swap of the target, not VmSize. The Job refuses more before the dump, and the MCP server refuses more data."
  type        = string
  default     = "2Gi"
}

variable "live_dump_rate" {
  description = "Bytes each second for the core pause estimate, from the resident size plus swap. The Job refuses a dump when twice the estimate plus 1 s is over the liveness budget."
  type        = string
  default     = "128Mi"
}

variable "baselines_enabled" {
  description = "Install the InspectBaseline resource, its admission policy, and the four baseline roles. The MCP server gets the reader role."
  type        = bool
  default     = false
}

variable "baselines_names" {
  description = "Record and compare the names of environment variables and arguments. Off by default."
  type        = bool
  default     = false
}

variable "redaction_names" {
  description = "More secret names for the values that get_frame and get_locals return."
  type        = list(string)
  default     = []
}

variable "redaction_patterns" {
  description = "More regular expressions (Go RE2) whose matches are redacted."
  type        = list(string)
  default     = []
}

variable "redaction_strict" {
  description = "Show no string, array, or map values of crash cores."
  type        = bool
  default     = false
}

variable "kernel_dir" {
  description = "Node folder as the host kernel sees it. Empty on normal nodes."
  type        = string
  default     = ""
}

variable "extra_values" {
  description = "More chart values. Helm deep-merges them over the values above, for example { agent = { resources = { ... } } }."
  type        = any
  default     = {}
}
