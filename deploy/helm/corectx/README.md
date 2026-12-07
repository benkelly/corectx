# corectx Helm chart

corectx captures core files from pods, writes a short crash card for each one, and
serves the crashes to AI agents over MCP.

```sh
kubectl create namespace corectx
kubectl -n corectx create secret generic corectx-s3 \
  --from-literal=access-key=<key> --from-literal=secret-key=<secret>
helm install corectx oci://ghcr.io/benkelly/charts/corectx --version <version> \
  -n corectx --set s3.endpoint=<host:port> --set s3.secure=true
```

The agent DaemonSet is privileged. It changes `kernel.core_pattern` and
`kernel.core_pipe_limit` on every node. Before you uninstall, read
[Uninstall](https://github.com/benkelly/corectx/blob/main/docs/quickstart.md#uninstall).

The MCP server has no authentication. Keep its Service inside the cluster, and reach it
with `kubectl port-forward`.

All values: [configuration](https://github.com/benkelly/corectx/blob/main/docs/configuration.md#chart-values).
