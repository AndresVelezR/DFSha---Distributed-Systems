# Deploying on AWS Academy

Three virtual machines, each running one ControlNode and one DataNode. An optional
fourth machine adds only a DataNode to demonstrate scaling. Nodes talk over the
VPC private IPs and the client runs on VM1.

| VM | Runs | Example private IP |
|---|---|---|
| vm1 | cn-01, dn-01 and the client | 172.31.0.11 |
| vm2 | cn-02 and dn-02 | 172.31.0.12 |
| vm3 | cn-03 and dn-03 | 172.31.0.13 |
| vm4 (optional) | dn-04 | 172.31.0.14 |

The IPs in the table are examples: use the real private IPs assigned by AWS in
every step.

## 1. Create the machines

In the Learner Lab EC2 console, launch three instances (four to demonstrate
scaling) with:

- Image: Ubuntu Server 24.04 LTS.
- Type: `t3.small` (2 GiB of memory) or larger.
- Key pair: `vockey`. The private key (`labsuser.pem`) is downloaded from
  *AWS Details* on the lab page.
- Disk: 20 GiB.
- All in the same VPC and subnet (the defaults work).

Create a security group named `dfsha` and attach it to every instance. Inbound
rules:

| Port | Source | Purpose |
|---|---|---|
| 22 | My IP | SSH from your computer |
| 8000 | the `dfsha` group | ControlNode API |
| 8001 | the `dfsha` group | DataNode blocks |
| 9000 | the `dfsha` group | Raft between ControlNodes |

Using the group itself as the source allows traffic between the VMs and nothing
else. No cluster port is exposed to the Internet.

Write down each instance's private IP. Private IPs do not change when the lab is
stopped and started; public IPs do, so check the public IP before each SSH session.

## 2. Generate the secrets (once, on your computer)

From the repository root, with the real private IPs:

```bash
python3 scripts/setup.py --out .secrets-aws --hosts 172.31.0.11,172.31.0.12,172.31.0.13,172.31.0.14
```

This creates the CA, the cluster certificate with those IPs, the keys and the
`demo` user. The password is stored in `.secrets-aws/credentials.txt`. Package what
the VMs need, without the CA key or the passwords:

```bash
tar --exclude=ca.key --exclude=credentials.txt -czf dfsha-secrets.tgz -C .secrets-aws .
```

Copy it to each VM:

```bash
scp -i labsuser.pem dfsha-secrets.tgz ubuntu@VM1_PUBLIC_IP:~
```

Adding a VM with a different IP later requires regenerating the certificate with
that IP included, so it is easier to create vm4 from the start even if it is only
turned on for the demo.

## 3. Prepare each VM

SSH in (`ssh -i labsuser.pem ubuntu@PUBLIC_IP`) and on each one run:

```bash
sudo apt-get update
sudo apt-get install -y docker.io docker-compose-v2 git python3
sudo usermod -aG docker ubuntu
exit
```

Log in again so the `docker` group takes effect, then:

```bash
git clone https://github.com/AndresVelezR/DFSha---Distributed-Systems.git dfsha
cd dfsha
mkdir -m 700 .secrets
tar -xzf ~/dfsha-secrets.tgz -C .secrets
rm ~/dfsha-secrets.tgz
cp deploy/aws/vm.env.example deploy/aws/vm1.env
nano deploy/aws/vm1.env
```

Put the real IPs in `vm1.env`. On vm2 the file is called `vm2.env` and only the
first three lines change (`cn-02`, `dn-02` and its IP), and so on for the rest.
`CN_PEERS` and `CONTROL_URLS` are identical on every VM.

## 4. Start the cluster

On each VM, with its own file:

```bash
docker compose --env-file deploy/aws/vm1.env -f deploy/aws/compose.yml up -d --build
docker compose --env-file deploy/aws/vm1.env -f deploy/aws/compose.yml ps
```

The first run takes a few minutes because it builds the images. A ControlNode
only starts answering once two of the three are up, because Raft needs a
majority. When all three VMs are up, from any of them:

```bash
curl --cacert .secrets/ca.crt https://172.31.0.11:8000/health
```

The response shows that node's role (`leader` or `follower`), who the leader is
and how many DataNodes are alive.

## 5. Use the client from VM1

```bash
export DFSHA_CONTROLS=https://172.31.0.11:8000,https://172.31.0.12:8000,https://172.31.0.13:8000
export DFSHA_CA=$HOME/dfsha/.secrets/ca.crt
python3 client/dfsha.py login demo
python3 client/dfsha.py mkdir /test
head -c 100M /dev/urandom > original.bin
python3 client/dfsha.py put original.bin /test/original.bin
python3 client/dfsha.py stat /test/original.bin
python3 client/dfsha.py get /test/original.bin copy.bin
sha256sum original.bin copy.bin
```

The `demo` password is in `.secrets-aws/credentials.txt` on your computer. `stat`
shows which DataNodes hold each block.

## 6. Failure and scaling tests

Run the commands in this section on the indicated VM, from `~/dfsha`. As a
shortcut:

```bash
dfsha-vm() { docker compose --env-file deploy/aws/vm$1.env -f deploy/aws/compose.yml "${@:2}"; }
```

- **A DataNode fails.** On vm2: `dfsha-vm 2 stop data`. From VM1, `get` keeps
  working with the other copies. After 9 s the leader marks it as down and starts
  restoring copies; `stat` shows `replicas_ok` going back to 2.
  To bring it back: `dfsha-vm 2 start data`.
- **The leader fails.** Find it with `/health`, then on that VM run
  `dfsha-vm N stop control`. Within seconds the other two elect a new leader and
  the client finds it on its own. You can also stop the whole instance from the
  EC2 console.
- **No majority.** With two ControlNodes stopped, the remaining one rejects
  operations with `503` instead of risking data.
- **Scaling.** On vm4, prepared like the others with `vm4.env`, start only the
  DataNode: `dfsha-vm 4 up -d --build data`. It shows up in
  `python3 client/dfsha.py status` and receives the next writes. Existing blocks
  move to it when the usage difference exceeds 10 %; to see it with little data,
  set `REBALANCE_THRESHOLD_PERCENT=2` in the `.env` files and recreate the
  ControlNodes with `up -d control`.

`stop` and `start` keep the data. Metadata and blocks live in `/var/lib/dfsha` on
each VM and survive lab shutdowns.
