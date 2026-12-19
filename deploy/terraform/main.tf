terraform {
  required_version = ">= 1.5"
  required_providers {
    helm = {
      source  = "hashicorp/helm"
      version = "~> 3.0"
    }
  }
}

resource "helm_release" "corectx" {
  name             = var.release_name
  namespace        = var.namespace
  create_namespace = var.create_namespace
  chart            = "${path.module}/../helm/corectx"

  # Helm deep-merges these two documents, so extra_values can set one nested key.
  values = [
    yamlencode({
      image = {
        repository = var.image_repository
        tag        = var.image_tag
      }
      s3 = {
        endpoint       = var.s3_endpoint
        bucket         = var.s3_bucket
        secure         = var.s3_secure
        existingSecret = var.s3_existing_secret
      }
      logFormat = var.log_format
      otel      = { endpoint = var.otel_endpoint }
      agent     = { kernelDir = var.kernel_dir }
      mcp       = { existingSecret = var.mcp_existing_secret }
      live = {
        enabled     = var.live_enabled
        bucket      = var.live_bucket
        s3          = { existingSecret = var.live_s3_existing_secret }
        keepCores   = var.live_keep_cores
        allowCore   = var.live_allow_core
        maxCoreSize = var.live_max_core_size
        dumpRate    = var.live_dump_rate
      }
      baselines = { enabled = var.baselines_enabled, names = var.baselines_names }
      redaction = { names = var.redaction_names, patterns = var.redaction_patterns, strict = var.redaction_strict }
    }),
    yamlencode(var.extra_values),
  ]
}
