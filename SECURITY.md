# Security

Homestead is young software that runs on your machines and listens on your
network. This page says plainly what it protects today, what it does not
protect yet, and how to tell us about a problem.

## Reporting a vulnerability

Please don't open a public issue for a security problem. Use GitHub's
private report instead: on this repository's **Security** tab, choose
**Report a vulnerability**.

Tell us what you found, how to reproduce it, and which version you ran
(the Nodes page shows each machine's version). We'll answer as soon as we can, and credit you in the
fix unless you'd rather we didn't. There is no bug bounty.

## Set the admin password first

**A new cluster is open.** Until you set the admin password, anyone who can
reach port 7443 on any of your machines can manage the cluster. Today that
also means running commands as root on every machine in it (see "What
Homestead does not protect against yet").

Set the password as soon as your first machine is up. The page shows a red
banner until you do.

## How the machines trust each other

- **The cluster has its own certificate authority (CA).** It is created
  when you set up the first machine. Every machine gets a certificate from
  it, which lasts 30 days and is renewed automatically. The keys are
  ML-DSA-65, a post-quantum signature scheme.
- **Every connection is encrypted.** Machine to machine, browser to
  machine, and command line to machine, all use TLS 1.3 with a hybrid
  post-quantum key exchange (X25519MLKEM768 and its relatives). A
  connection that doesn't offer one is refused. That is why older browsers
  can't open the page.
- **Being on the network proves nothing.** Homestead finds machines on your
  network, but only trusts one that has a certificate from the cluster's CA
  and is on the cluster's member list.
- **Joining needs your approval.** A new machine and the web page each show
  a six-digit code. You approve the machine only if the two codes match.
  The exchange behind the codes is built so that neither side can choose
  its code after seeing the other's, so a machine in the middle can't fake
  a match.
- **Removing a machine locks it out at once.** It is no longer on the
  member list, so the cluster refuses it from then on.

## Who can manage the cluster

- **The admin**, with the admin password. The cluster keeps only an
  Argon2id hash of it. A browser login lasts 30 days.
- **Scripts**, with API tokens, each either read-only or read-write. The
  cluster keeps
  only a hash of each token and of each login session, never the token or
  session itself.
- **Someone at the machine**, through a local socket that only root can
  open: the local commands are run with `sudo homestead ...`.
- **A machine is not the admin.** A machine's certificate can't be used to
  act as the admin.

## What each machine keeps

The cluster's state lives in a store that the machines copy between them.

- **Machines that can lead** (the default) keep a full copy of the store,
  and their own copy of the key that opens the cluster's secrets. Among
  those secrets is the CA's private key.
  - Machines start without anyone typing a passphrase, so each one's copy
    of that key is opened by a key on the same disk.
  - So anyone with root on such a machine, or with its disk in hand,
    controls the cluster.
- **Machines set to "never lead"** keep no store and no key to the secrets.
- **In the store, secrets are encrypted.** The rest of the store is not
  yet: container definitions, for example, are readable on the disk of
  every machine that can lead.
- **Each machine's own private key** is on its disk, readable only by
  root.

Homestead doesn't encrypt disks. If a machine could be stolen or lost, and
it can lead, encrypt its disk, or set it to "never lead".

## Removing a machine

- **If it is online:** it stops its containers, and deletes its keys, its
  certificates and its copy of the store.
- **If it is offline:** it does the same when it comes back and the
  cluster refuses it.
- **Deleting isn't erasing.** On an SD card or SSD, deleted data stays
  readable until the drive reuses the space. Disk encryption is what
  protects a machine you no longer have.

## What Homestead does not protect against yet

- **The daemon runs as root.** A bug in it could give an attacker root on
  every machine in the cluster.
- **A container definition can do anything root can.** Homestead passes
  most container settings to Podman without checking them. Anyone who can
  save a container can take over every machine. Give the admin password,
  or a read-write token, only to people you would give root to.
- **The store isn't encrypted at rest**, apart from secrets.
- **Browsers don't trust the page's certificate.** It comes from the
  cluster's own CA, so your browser warns you the first time.
- **The Doctor's Run button runs commands as root.** It runs only the
  Doctor's own fix for a check, such as installing Podman, never a command
  sent from the page. It is still root, from a web page.
- **Finding machines on the network is open.** Homestead announces itself
  on your local network, so anyone there can see that it runs.

## What we're working on

These are designs, not yet built, and they may change.

- **Running without root.** The daemon and its containers would run as
  their own account, each container in a user namespace of its own, with
  a short list of container settings that are allowed. Root would be used
  only by a person typing `sudo` at the machine.
- **Keys at rest.** The whole store would be encrypted, record by record.
  Each machine would get a **Store CA** choice: only machines that store the
  CA could lead. It would default on for a machine whose disk is
  encrypted, and off otherwise. The page would warn about a machine that
  stores the CA on a disk that isn't encrypted.

## Running Homestead more safely today

- Set the admin password as soon as the first machine is up.
- Keep port 7443 on a network you trust. Don't expose it to the internet.
- Set machines that could be stolen, or that you trust less, to "never
  lead".
- Encrypt the disks of the machines that can lead, where you can.
- Treat the admin password like the root password of every machine in the
  cluster, because today it is.
