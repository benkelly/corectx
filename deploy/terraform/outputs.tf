output "namespace" {
  description = "Namespace of the release."
  value       = helm_release.corectx.namespace
}

output "mcp_service" {
  description = "In-cluster address of the MCP server."
  value       = "${var.release_name}-mcp.${var.namespace}.svc:8080"
}

output "port_forward_command" {
  description = "Command that makes the MCP server reachable at http://localhost:8080/mcp."
  value       = "kubectl -n ${var.namespace} port-forward svc/${var.release_name}-mcp 8080:8080"
}
