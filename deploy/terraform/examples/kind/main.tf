# Installs corectx into the demo kind cluster. Run "make demo" first, so that the
# cluster, the images, the S3 store, and the corectx-s3 Secret exist.
provider "helm" {
  kubernetes = {
    config_path    = "~/.kube/config"
    config_context = "kind-corectx"
  }
}

variable "kernel_dir" {
  description = "The kernel's path to <repo>/.demo: /run/host_virtiofs<repo>/.demo on Docker Desktop, or <repo>/.demo on Linux."
  type        = string
}

variable "otel_endpoint" {
  description = "Optional OTLP/HTTP endpoint for crash events."
  type        = string
  default     = ""
}

module "corectx" {
  source = "../.."

  image_repository = "corectx"
  image_tag        = "dev"
  s3_endpoint      = "s3.corectx.svc:7070"
  s3_secure        = false
  create_namespace = false
  kernel_dir       = var.kernel_dir
  otel_endpoint    = var.otel_endpoint
}

output "port_forward_command" {
  value = module.corectx.port_forward_command
}
