# AX Fleet and Actor Status Board

This tool serves a local, read-only status dashboard for the AX fleet, shared gVisor worker pool, and out-of-sandbox security proxies. It uses only the Go standard library and zero third-party JavaScript packages.

## Quickstart (Live Cluster)

Run the board against `kage-management` using the `kage-adc` kubeconfig context:

```bash
cd deploy/ax/demo-status-board
PATH="$HOME/bin:$PATH" go run . --kube-context=kage-adc
```

Open `http://127.0.0.1:8088` in a browser. The server binds to `127.0.0.1` by default and refreshes every 2 seconds over Server-Sent Events (`GET /api/events`).

## Snapshot Mode and Mock Replay

Print one live JSON snapshot and exit:

```bash
cd deploy/ax/demo-status-board
PATH="$HOME/bin:$PATH" go run . --kube-context=kage-adc --once
```

Run the interactive mock replay mode without a cluster:

```bash
cd deploy/ax/demo-status-board
go run . --mock
```

## Verification

Run the race-enabled test suite and `go vet`:

```bash
cd deploy/ax/demo-status-board
go test -race -count=1 ./...
go vet ./...
```
