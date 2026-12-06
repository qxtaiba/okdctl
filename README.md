# okdctl

[![CI](https://github.com/qxtaiba/okdctl/actions/workflows/ci.yml/badge.svg?branch=develop)](https://github.com/qxtaiba/okdctl/actions/workflows/ci.yml)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

okdctl is a lifecycle tool for one OKD cluster on Proxmox VE: define the
cluster in one file, bring it up, change it, and take it down again, from a
single binary with no host of its own.

## Where the project stands

okdctl installs a cluster with the OKD agent-based installer through a
direct Proxmox VE driver. `okdctl up` runs from a macOS or Linux machine
that reaches the Proxmox API and the cluster network; it needs no bastion.
The first install against real hardware is still pending, so treat the
install and Day 2 paths as new.

### Before the install

- `okdctl init` opens the configuration wizard and writes `okdctl.yaml`.
  The Proxmox API token never enters that file. The wizard writes it to
  `okdctl.env` beside it, mode 0600, and `PROXMOX_VE_API_TOKEN` or
  `PROXMOX_VE_INSECURE` in the environment overrides what the file holds.
  `okdctl init --minimal` writes the three-node starter file without the
  wizard. The wizard's review screen ends on "save and exit".
- A pull secret file and an SSH public key, named under `files:` as
  `pull_secret` and `ssh_public_key`. Both are baked into the ISO.
- Three DNS records on every resolver the configuration lists:
  `api.<cluster>.<domain>` and `api-int.<cluster>.<domain>` pointing at the
  API VIP, `*.apps.<cluster>.<domain>` pointing at the ingress VIP. The
  preflight queries each resolver for them directly, so `/etc/hosts`
  entries do not count.
- `okdctl config validate` checks the file against the schema and prints
  the node table it produces: name, role, VMID, MAC, address, host, CPU,
  memory and disk sizes for every control-plane and worker node. The MACs
  are a preview until `up` mints the infra-ID. `okdctl config show` prints
  the file as the loader read it.

### Installing

1. `okdctl doctor` runs the preflight read-only. On Proxmox: API token
   privileges, PVE version, CPU flags, free memory per host, VMID and
   address collisions, storage content types and the bridge on every target
   node. On this machine: the three DNS names through every resolver, the
   time sources and the local clock. `--output json` prints the findings
   as an array.
2. `okdctl up --dry-run` prints the node table, the step list and the
   preflight findings and writes nothing under `cluster/` (the run log is
   still appended). It exits 0 when no check fails, 2 when one does.
3. `okdctl up` installs the cluster in fourteen steps: check, write
   `cluster/record.json`, pin `openshift-install`, `oc` and `nmstatectl`
   under `bin/`, render the installer inputs, build the agent ISO, upload
   it, create and start the VMs, wait for bootstrap and for the install
   (a node that stalls past the installer's own stage timeout is reset
   once), settle the cluster, apply `handoff/secrets` then
   `handoff/manifests` when `handoff.enabled` is set, detach and delete the
   ISO, and hand over. It ends by printing the kubeconfig path, the
   kubeadmin password path and the three DNS records to keep. A run that
   is interrupted resumes at the first step not yet done when `up` is run
   again.
4. `okdctl kubeconfig` prints `cluster/auth/kubeconfig`; `--output-file`
   writes it to a path instead.

Everything the install produces lives under `cluster/`, directory 0700 and
files 0600: the record, the installer state, the ISO until `detach-media`
removes it, and `auth/`. Delete nothing there by hand; `up` reads it to
resume. Once a VM exists, a change to an input baked into the ISO (master
names and addresses, VIPs, networking (CIDRs, gateway, VLAN, DNS, NTP),
release, pull secret, SSH key, extra manifests) is refused; change it back
or destroy the cluster.

### Day 2

The file is the desired state: edit `okdctl.yaml` and `okdctl apply`
reconciles the VMs and the nodes with it. `apply` and the `node` verbs read
the record `up` wrote and refuse a workspace without one; `status` shows
the preview node table without it and `destroy` reads the cluster's tag
from the VMs.

1. `okdctl apply --dry-run` prints the plan as a table of every node with
   its spec, what Proxmox and Kubernetes hold and the actions, then the
   step list, and changes nothing. A worker added to the file is `create,
   join`; a changed CPU or memory is `reconfigure` then `power-cycle`; a
   disk grown in the file is `grow`; a VM carrying the cluster's tag that
   the file no longer describes is `unmanaged` until `--prune` names it.
   Any other difference (name, MAC, bridge, VLAN, machine type, firmware,
   CPU type, a disk's storage, a disk smaller than the VM's) is refused by
   field and nothing runs. It exits 0 when the cluster matches, 7 when
   actions are pending and 2 when a row is refused.
2. `okdctl apply` runs the plan: the non-disruptive steps first
   (reconfigure, grow, eject), then the join batch, then the disruptive
   ones one node at a time: every prune, then the worker power cycles,
   then the masters', each master gated on etcd before and after, and the
   `lifecycle.before_next_node` hook run before each disruptive node after
   the first. A power cycle or a prune drains the node first and needs
   `--yes`; without it the plan prints and exits 7. `--prune` removes
   every unmanaged tagged VM and `--prune=<name>` that one; write the `=`
   form, a space-separated name is not read. A node cordoned by hand is
   uncordoned by `apply`, because cordon is not in the configuration.
   While the cluster API does not answer, a row that needs it (create,
   join, prune, power cycle, eject) is refused and only reconfigure and
   grow run. An interrupted run resumes at the first step not yet done.
3. `okdctl node add` raises `workers.count` by `--count` (default 1),
   saves the file and applies: the new workers boot one join ISO built
   with `oc adm node-image create` and their CSRs are approved by
   identity. The join ISO carries a cluster token that lasts 48 hours and
   is detached and deleted once the nodes join.
4. `okdctl node remove <name>` drops the worker from the file, pinning the
   others under `nodes:` so their names and addresses stay, and applies
   with `--prune=<name>`: cordon, drain, delete the Node, delete the VM. A
   master cannot be removed.
5. `okdctl node resize <name|masters|workers>` sets `--cpu`,
   `--memory-mib` and `--disk n=size_gib` (repeatable) on one node or on a
   role's defaults and applies: CPU and memory are queued on the VM and
   take effect at the power cycle, a disk grows live on Proxmox (the
   filesystem inside does not grow yet).
6. `okdctl status` shows the record, whether the API answers, the cluster
   version, every node against Proxmox and Kubernetes, the operators not
   yet settled, the pending CSRs and the gaps an install leaves (image
   registry Removed, no default StorageClass). It is read-only; `--output
   json` prints the same fields as one object.
7. `okdctl destroy --yes --confirm-cluster <name>` stops and deletes every
   VM carrying the cluster's tag, deletes its ISO volumes and removes
   `cluster/`, the record last and only once Proxmox shows no tagged VM.
   `handoff/`, `backups/`, `bin/` and `okdctl.log` stay. Both flags are
   required (exit 64 without them) and the name must match `cluster.name`
   (exit 2 otherwise). `--dry-run` lists what would go.

The node verbs edit and save the file first, also with `--dry-run`, and
pass `--yes` and `--dry-run` through; their exit codes are `apply`'s, plus
64 for a bad `--count` or a resize with no size flag.

`okdctl releases list` and `okdctl releases show` browse the OKD release
catalogue.

The configuration schema is v3 only. The loader refuses a v2 file and
points at `docs/migration.md`, which maps every v2 key to its v3 home.
Two complete examples live under `configs/examples/`; both pass
`okdctl config validate`.

## What it isn't

- Not a managed service and not a wrapper around a hosted installer.
- Not k3s or microk8s. This is upstream OKD with the full operator surface.
- Not multi-cluster or multi-tenant; one cluster per `okdctl.yaml`.
- Not a stable product yet. The config schema changes between minors; pin
  your version.

okdctl collects no telemetry and no analytics.

## Building

```sh
make build        # ./bin/okdctl
make test
make lint         # the CI-pinned golangci-lint
```

Go version and toolchain come from `go.mod`.

## Layout

- `cmd/okdctl` is the entry point.
- `internal/cli` is the cobra command tree.
- `internal/config` is the v3 configuration schema, its loader and the
  validators.
- `internal/model` derives every node identity (name, VMID, MAC, address,
  host) from the configuration; nothing else computes one.
- `internal/credentials` reads and writes the `okdctl.env` sidecar and
  merges the environment over it.
- `internal/workspace` owns the on-disk layout under the directory that
  holds `okdctl.yaml`.
- `internal/proxmox` is the Proxmox VE driver behind the `Driver`
  interface, with the preflight `doctor` and `up` run.
- `internal/agent` drives the agent installer: the rendered inputs, the
  pinned tools, the ISO, the join ISO, the rendezvous API and the
  supervised `wait-for`.
- `internal/cluster` runs the pinned `oc` for CSR approval, the health and
  status reads, the node verbs (cordon, drain, delete, power off) and the
  etcd gate.
- `internal/handoff` applies the operator's `handoff/` directories after
  the install.
- `internal/engine` observes the workspace, the Proxmox cluster and the
  nodes, plans `apply` from the difference and runs `up`, `apply` and
  `destroy` over the step engine; `status` renders its observation.
- `internal/steps` is the step engine and its progress reporter.
- `internal/tui` is the wizard framework, its steps and the terminal
  styling.

See `docs/architecture/wizard.md` for the wizard's design.

## License

Apache 2.0. See [LICENSE](LICENSE).
