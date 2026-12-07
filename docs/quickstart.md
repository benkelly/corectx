# Quickstart

This page has three paths. Try the demo on your machine, install corectx in a cluster,
or analyse one core file by hand.

## Try the demo

You need Docker, `kind`, `kubectl`, and `helm`. Give Docker Desktop about 8 GB of memory,
and keep about 15 GB of disk free.

```sh
make demo        # kind cluster, chart install, two crashes, two cards
make demo-ask    # OpenCode explains the C crash with the MCP tools (uses a model)
make demo-down   # delete the cluster and restore the kernel settings
```

The demo changes `kernel.core_pattern` and `kernel.core_pipe_limit` for the whole Docker
host. Always run `make demo-down` when you finish.

## Install in a cluster

1. Create an S3 bucket, or use an existing one. The agent creates the bucket if it is
   missing and the credentials allow it.
2. Create the Secret with the S3 credentials:

   ```sh
   kubectl create namespace corectx
   kubectl -n corectx create secret generic corectx-s3 \
     --from-literal=access-key=<key> --from-literal=secret-key=<secret>
   ```

3. Install the chart from GitHub Packages. Replace the version with the latest release:

   ```sh
   helm install corectx oci://ghcr.io/benkelly/charts/corectx --version 0.4.0 \
     -n corectx --set s3.endpoint=s3.eu-west-1.amazonaws.com --set s3.secure=true
   ```

4. Make sure that the agent runs on each node:

   ```sh
   kubectl -n corectx get pods -l app.kubernetes.io/component=agent -o wide
   ```

To install with Terraform, use the module in `deploy/terraform`. Read
[configuration](configuration.md#terraform-variables).

For the next crash in any pod, the agent log shows one "crash uploaded" event. The
crash folder in the bucket has the core, the binary, the libraries, `meta.json`,
`crash.json`, and `card.md`.

Go programs need `GOTRACEBACK=crash`, and they must not run as PID 1. Read
[troubleshooting](troubleshooting.md#a-go-program-crashes-without-a-core).

## Connect an agent

> [!WARNING]
> The MCP server has no authentication. Reach it only through `kubectl port-forward`,
> and do not expose its Service outside the cluster.

```sh
kubectl -n corectx port-forward svc/corectx-mcp 8080:8080
```

Then add `http://localhost:8080/mcp` as a remote MCP server. The `opencode.jsonc` in
this repository does this for OpenCode. Ask, for example: "Use the corectx tools.
Explain the newest crash."

## Analyse one core file

You need gdb 16 or later for C, C++, and Rust, or dlv for Go.

```sh
make build
bin/corectx analyse core.1234 ./myprogram
```

If the core comes from another machine, also give a folder with that machine's shared
libraries, as the third argument.

## Uninstall

1. Remove the release:

   ```sh
   helm uninstall corectx -n corectx
   ```

2. Restore the kernel settings on each node. Each debug pod copies the saved values
   back and removes the `.orig` files. If you changed `agent.nodeDir`, replace
   `/var/lib/corectx`:

   ```sh
   for node in $(kubectl get nodes -o name); do
     kubectl debug "$node" --profile=sysadmin --image=busybox -- chroot /host sh -c \
       'd=/var/lib/corectx; for n in core_pattern core_pipe_limit; do [ -f $d/$n.orig ] && cat $d/$n.orig > /proc/sys/kernel/$n && rm $d/$n.orig; done; echo restored'
   done
   ```

   Each debug pod logs `restored`. If you skip this step, the kernel keeps sending cores
   to the removed helper.

3. Delete the finished debug pods:

   ```sh
   kubectl get pods -o name | grep node-debugger | xargs kubectl delete
   ```
