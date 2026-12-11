# The live variables reach the chart values (L3 decision 1). The Helm provider is a mock,
# so the test needs no cluster.
mock_provider "helm" {}

variables {
  s3_endpoint = "s3.example:9000"
}

run "live_bucket" {
  command = plan
  variables {
    live_bucket             = "corectx-live"
    live_s3_existing_secret = "corectx-live-keys"
    live_keep_cores         = "12h"
    live_allow_core         = true
    live_max_core_size      = "1Gi"
    live_dump_rate          = "64Mi"
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).live.bucket == "corectx-live"
    error_message = "live_bucket does not reach live.bucket"
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).live.s3.existingSecret == "corectx-live-keys"
    error_message = "live_s3_existing_secret does not reach live.s3.existingSecret"
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).live.keepCores == "12h"
    error_message = "live_keep_cores does not reach live.keepCores"
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).live.allowCore == true
    error_message = "live_allow_core does not reach live.allowCore"
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).live.maxCoreSize == "1Gi"
    error_message = "live_max_core_size does not reach live.maxCoreSize"
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).live.dumpRate == "64Mi"
    error_message = "live_dump_rate does not reach live.dumpRate"
  }
}

run "defaults" {
  command = plan
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).live.bucket == "" && yamldecode(helm_release.corectx.values[0]).live.keepCores == "24h" && yamldecode(helm_release.corectx.values[0]).live.allowCore == false && yamldecode(helm_release.corectx.values[0]).live.maxCoreSize == "2Gi" && yamldecode(helm_release.corectx.values[0]).live.dumpRate == "128Mi"
    error_message = "the defaults differ from the chart: live.bucket empty, live.keepCores 24h, live.allowCore false, live.maxCoreSize 2Gi, live.dumpRate 128Mi"
  }
}
