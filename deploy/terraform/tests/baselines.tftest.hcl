# baselines_enabled reaches the chart value. The Helm provider is a mock, so the test
# needs no cluster.
mock_provider "helm" {}

variables {
  s3_endpoint = "s3.example:9000"
}

run "baselines_enabled" {
  command = plan
  variables {
    baselines_enabled = true
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).baselines.enabled == true
    error_message = "baselines_enabled does not reach baselines.enabled"
  }
}

run "baselines_names" {
  command = plan
  variables {
    baselines_names = true
  }
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).baselines.names == true
    error_message = "baselines_names does not reach baselines.names"
  }
}

run "baselines_defaults" {
  command = plan
  assert {
    condition     = yamldecode(helm_release.corectx.values[0]).baselines.enabled == false && yamldecode(helm_release.corectx.values[0]).baselines.names == false
    error_message = "the default differs from the chart: baselines.enabled false, baselines.names false"
  }
}
