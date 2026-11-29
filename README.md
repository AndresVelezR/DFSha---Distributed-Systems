# DFSha — Highly Available Distributed File System

[![DFSha tests](https://github.com/AndresVelezR/DFSha---Distributed-Systems/actions/workflows/ci.yml/badge.svg)](https://github.com/AndresVelezR/DFSha---Distributed-Systems/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/Go-1.25-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.10%2B-3776AB?logo=python&logoColor=white)
![Docker](https://img.shields.io/badge/Docker-Compose-2496ED?logo=docker&logoColor=white)

A block-based distributed file system written in Go, with Raft-replicated metadata,
encrypted block replicas, automatic repair and rebalancing, and mutual TLS between nodes.
It keeps serving reads and writes when any single node fails, and it refuses writes
instead of risking data when there is no majority.

📺 [Project presentation (video, Spanish)](https://drive.google.com/file/d/19qdiS1dyJMzTcFCnpfAbfjLudaWD5bxc/view?usp=sharing)

## Highlights

- **Highly available metadata** — three ControlNodes agree on every change through Raft
  ([hashicorp/raft](https://github.com/hashicorp/raft)); leader failover is transparent to the client.
- **Replicated, encrypted storage** — each block is stored on two different DataNodes and encrypted
  at rest with AES-256-GCM; every read is verified against the block's SHA-256.
- **Data never goes through the control plane** — the client gets a plan from the leader and moves
  blocks directly to and from the DataNodes, in parallel.
- **Self-healing** — the leader detects dead nodes via heartbeats, restores missing replicas,
  rebalances blocks onto new nodes and garbage-collects orphans.
- **Security** — private CA, HTTPS everywhere, mutual TLS for Raft, bcrypt passwords, and short-lived
  HMAC-signed capabilities scoped to a single node and block.
- **Tested end to end** — unit tests in Go and Python plus a 15-scenario integration test that runs a
  real 7-process cluster with TLS and injects failures.

## Architecture

```mermaid
flowchart LR
  C[Client] -- plans and metadata --> L[ControlNode leader]
  L <-- Raft --> F1[ControlNode]
  L <-- Raft --> F2[ControlNode]
  C -- blocks --> D1[DataNode 1]
  C -- blocks --> D2[DataNode 2]
  C -- blocks --> D3[DataNode 3]
  D1 -- replica --> D2
  D1 & D2 & D3 -- heartbeat --> L
```

A file is split into blocks of 8 to 64 MiB; the block size adapts to the file size and the number
of nodes. Each block is stored on two distinct DataNodes, encrypted on disk. Three ControlNodes keep
the metadata (which blocks make up each file and where each one lives) and replicate it with Raft,
so the system keeps working if any one of them goes down.

To upload, the client asks the leader for a plan, sends each block to its first DataNode (which
forwards it to the replica), and commits. The leader verifies with every DataNode that the copies
exist and were uploaded by that user before the file becomes visible. Each user has a private
directory tree and only sees their own files.

## Tech stack

| Area | Technologies |
|---|---|
| Nodes | Go 1.25, `net/http`, hashicorp/raft + BoltDB |
| Security | TLS 1.2+, private CA, mTLS, AES-256-GCM, bcrypt, HMAC-SHA256 tokens |
| Client | Python 3 standard library only (CLI + API) |
| Infrastructure | Docker, Docker Compose, AWS EC2 (multi-VM deployment) |
| CI | GitHub Actions: Go tests and vet, Python tests, integration test |

## Quick start

Requires Docker with Compose and Python 3.10+. Go is not needed.

```bash
python3 scripts/setup.py
docker compose up -d --build cn1 cn2 cn3 dn1 dn2 dn3
docker compose ps
python3 scripts/demo.py
```

`setup.py` generates the CA, certificates, keys and a `demo` user in `.secrets/`; the password is in
`.secrets/credentials.txt`. That folder is git-ignored and must not be regenerated once data exists,
because blocks encrypted with the old key could no longer be decrypted. `demo.py` uploads and
downloads a test file and checks every operation.

## Using the client

With Docker, the client runs in a container that mounts the project folder at `/work`:

```bash
alias dfsha='docker compose --profile tools run --rm client'
dfsha login demo
dfsha mkdir /photos
dfsha cd /photos
dfsha put /work/README.md readme.md
dfsha ls
dfsha stat readme.md
dfsha get readme.md /work/copy.md
dfsha status
```

| Group | Commands |
|---|---|
| File system | `ls`, `cd`, `pwd`, `mkdir`, `rmdir`, `rm`, `mv`, `stat` |
| Transfer | `put` (or `send`), `get` (or `receive`), with `--workers N` |
| Access | `open PATH --mode r/w`, `lock`, `read PATH OFFSET LENGTH --output FILE`, `write HANDLE FILE --offset N`, `close HANDLE` |
| Cluster | `status` |

`write` never modifies blocks in place: it builds a new version of the file and publishes it as a
whole (copy-on-write), so readers that already have the file open keep seeing the previous version.

## Failure testing

```bash
docker compose stop dn1        # a DataNode fails: get uses the other replica
docker compose start dn1
docker compose stop cn1        # if it was the leader, the other two elect a new one
docker compose start cn1
docker compose --profile scale up -d dn4   # hot-add a fourth DataNode
docker compose logs -f cn1 cn2 cn3         # watch repairs and rebalancing
```

`stop` and `start` keep the data. `docker compose down -v` deletes the volumes and all data with them.

## Automated tests

Requires Go 1.25+ and Python 3.10+.

```bash
python3 scripts/test.py
```

Runs the Go and Python unit tests, `go vet`, and the integration test, which starts 3 ControlNodes
and 4 DataNodes as real processes with TLS and covers:

- uploads, downloads, range reads and copy-on-write writes;
- per-user isolation and block access permissions;
- corrupt block detection, fallback to another replica and repair;
- DataNode failure, leader failure and election, and full cluster restart without data loss;
- hot-adding a DataNode and rebalancing;
- rejecting writes without a Raft majority.

`--extended` adds the slow scenarios (reservation renewal and expiry, orphan garbage collection).
Results are written to `results/integration.json`.

## Configuration

Parameters are read from environment variables; `.env.example` lists the defaults.

| Variable | Default | What it controls |
|---|---|---|
| `REPLICATION_FACTOR` | 2 | Copies per block, never more than DataNodes − 1 |
| `BLOCK_SIZE_MIN_MB`, `BLOCK_SIZE_MAX_MB` | 8, 64 | Block size range |
| `BLOCKS_PER_NODE` | 4 | Minimum blocks per node a file should produce |
| `HEARTBEAT_MS`, `HEARTBEAT_MISSES` | 3000, 3 | A DataNode is considered down after 9 s |
| `WRITE_LEASE_SECONDS` | 60 | Write reservation duration |
| `MAINTENANCE_MS` | 5000 | How often the leader repairs and rebalances |
| `GC_GRACE_SECONDS` | 120 | Wait before deleting unused blocks |
| `FULL_THRESHOLD_PERCENT` | 90 | Usage at which a DataNode stops receiving blocks |
| `REBALANCE_THRESHOLD_PERCENT` | 10 | Usage difference that triggers rebalancing |
| `CAPACITY_BYTES` | 1 GiB | Space each DataNode offers |

## Deploying on AWS

See [deploy/aws/README.md](deploy/aws/README.md) for a step-by-step multi-VM deployment on EC2.

## Project structure

| Path | Contents |
|---|---|
| `cmd/controlnode` | ControlNode: metadata, Raft, upload/download plans, maintenance |
| `cmd/datanode` | DataNode: stores, encrypts, serves and replicates blocks |
| `cmd/admin` | Generates the CA, certificates, keys and users |
| `internal/common` | Shared TLS, secrets and signed capabilities |
| `client` | Python CLI client with no dependencies |
| `docker`, `docker-compose.yml` | Images and a local 3 + 3 node cluster |
| `deploy/aws` | Multi-VM deployment on AWS |
| `scripts` | Setup, build, tests and demo |
| `docs/reports` | Design reports in LaTeX and PDF (Spanish) |

## Design reports

The full design, APIs, algorithms and test results are documented in the course reports (Spanish):

- [Milestone 1 — Specification](docs/reports/milestone-1/milestone-1-specification.pdf)
- [Milestone 2 — Architecture and communications](docs/reports/milestone-2/milestone-2-architecture-and-communications.pdf)
- [Final report](docs/reports/final/final-report.pdf)

## Authors

Built for ST0263 Special Topics in Telematics / SI3007 Distributed Systems at Universidad EAFIT (2026-2)
by **Andrés Vélez Rendón** and **Jose Luis Restrepo**.

Andrés Vélez Rendón authored most of the codebase (43 of 46 commits), including:

- ControlNode and DataNode architecture and refactoring, upload planning and block placement;
- client CLI, parallel streaming transfers and retries with backoff;
- fault tolerance during uploads and leader elections, and DataNode concurrency fixes;
- hot scaling with a fourth DataNode and the multi-VM AWS deployment;
- unit and integration tests, and the project reports.
