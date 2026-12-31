# Security

Homestead is young software that runs on your machines and listens on your
network. This page says plainly what it protects today, what it does not
protect yet, and how to tell us about a problem.

## Reporting a vulnerability

Please don't open a public issue for a security problem. Use GitHub's
private report instead: on this repository's **Security** tab, choose
**Report a vulnerability**.

Tell us what you found, how to reproduce it, and which version you ran
(the Nodes page shows each machine's version). We'll answer as soon as we
can, and credit you in the fix unless you'd rather we didn't. There is no
bug bounty.

## Set the admin password first

**A new cluster is open.** Until you set the admin password, anyone who can
reach port 7443 on any of your machines can manage the cluster. Today that
also means running containers on every machine in it, pushing images to
the cluster's registry, and opening any folder outside the system's own
to Homestead (see "What Homestead does not protect against yet"). An
assistant can do it too, through `/mcp`, with no token. Anyone
who can reach port 7422 can push to and fetch every image recipe, with any
SSH key or none.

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
- **Git uses a second port, 7422, over SSH** (the default; a cluster
  setting). It takes the post-quantum key exchange `mlkem768x25519-sha256`
  alone, and serves git's push and fetch and nothing else: no shell, no
  forwarding, no other command. The cluster has one SSH host key, sealed in
  its store, and your client trusts it on the first connection.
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
  cluster keeps only a hash of each token and of each login session, never
  the token or session itself.
- **Assistants**, over MCP ([Assistants](docs/mcp.md)), as scripts can, and
  no more: each tool is a call of the API, checked as any other.
  - `homestead mcp` uses the login saved on your computer, which may write.
    Its `--read-only` leaves out the tools that write, but doesn't narrow
    the login.
  - `/mcp`, on port 7443, takes an API token alone, never a browser's login.
    A read-only token gets the tools that only read.
  - A web page you visit can't use `/mcp` through your browser. A request
    from another site's page is refused. A page whose own name is made to
    point at your machine doesn't get that far: the machine's certificate
    doesn't have that name, so the browser refuses the connection. Don't
    click through such a warning.
  - What an assistant reads goes to the company that runs its model. The
    values of `Environment=` lines and secrets are hidden from it; the rest
    of a container's file, and what its logs print, are not.
  - Logs, build output and recipes can hold text written to trick an
    assistant. Homestead marks it as text not to follow, which a model may
    do all the same. The token's scope is the limit.
- **Someone at the machine**, through a local socket that only the
  `homestead` account and root can open: the local commands are run with
  `sudo homestead ...`.
- **Other accounts on the machine can't use the services' port.** A
  machine with Store CA on runs the cluster's services in a Podman
  container, which the daemon calls on 127.0.0.1:7444 (by default), a port
  every account on the machine can reach. The calls go over TLS, and the daemon sends
  one only to the certificate it made for the services, so a program that
  took the port first gets no call and no token. Each call carries the
  token, and so does each of the services' calls to the daemon. The token
  and the certificate's key are in the data directory, which only the
  `homestead` account can read, and in the container's environment.
- **SSH keys you add** (`homestead ssh-key add`), which may push to and
  fetch every image recipe, once the password is set. A key can't call the
  API, so it can't deploy; but a push builds the image, which runs the
  recipe's commands on a build machine, in a builder container with none of
  the cluster's secrets or folders, and with the network.
- **A recipe's git server** that you name gets the secret you name for it:
  an HTTPS token is sent to it, an SSH private key signs in to it. Its SSH
  host key is trusted at the first fetch.
- **Registry clients**, with the admin password, in a Basic login under
  any user name: pushes and pulls of the cluster's images at `/v2/` on
  port 7443 need it, once it is set.
- **Every account on a machine can pull the cluster's images**, with no
  password, from 127.0.0.1:7445 (by default), where the `homestead` account's Podman
  pulls them. Nothing off the machine reaches that port, and it takes
  pulls alone.
- **A machine is not the admin.** A machine's certificate can't be used to
  act as the admin. A machine with Store CA on holds the store, though, so
  it can change anything in it, and the cluster's images too, without the
  password. A machine with Store CA off can only pull the images.

## What each machine keeps

The cluster's state lives in a store that the machines copy between them.
Each machine has a **Store CA** box, on the Nodes page and on its own page.

- **Machines with Store CA on** keep a full copy of the store, and their
  own copy of the cluster's data key, which opens it. The store holds the
  cluster's secrets, and among them is the CA's private key. Only these
  machines can lead.
  - Machines start without anyone typing a passphrase, so each one's copy
    of the data key is opened by a key on the same disk.
  - So anyone with root on such a machine, or with its disk in hand,
    controls the cluster. Encrypting the store doesn't change that for a
    disk that isn't encrypted: the key that opens the store is on it too.
    That is why the page warns about such a machine.
  - They also keep a copy of every Cluster folder, the cluster's images
    included, in their services' Podman volume. On a Mac, that is inside
    Podman's Linux VM disk.
- **Machines with Store CA off** keep no store and no data key, and can't
  lead. Turning the box off deletes the machine's copies of both. It keeps
  the machine's copies of the Cluster folders, so that they catch up if the
  box is turned on again: removing the machine deletes them.
- **The box's default comes from the disk.** As each machine starts,
  Homestead checks whether its data directory is on an encrypted disk:
  dm-crypt (such as LUKS) on Linux, FileVault on macOS. A machine that
  joins starts with Store CA on if its disk is encrypted, and off if it
  isn't or if Homestead can't tell. A machine with a battery starts with it
  off, whatever its disk, because a laptop leaves the house. The machine
  that creates the cluster has it on, whatever its disk, because a cluster
  needs a machine that can lead. You can change the box for any machine,
  but Homestead refuses to turn it off for the last machine that has it on.
- **The page warns about a machine that stores the CA on a disk that isn't
  encrypted.** The Nodes page flags it "CA on an unencrypted disk", and its
  own page says that anyone who takes the disk can read the CA key and
  secrets.
- **Each machine's own private key** is on its disk, readable only by
  the `homestead` account.
- **A deleted image stays on the machines for a while.** Its layers stay
  on every machine with Store CA on until an hour after the last push,
  when the registry deletes what no tag names, and on each machine that
  pulled it, in Podman's storage. Don't push an image with a secret in it.

In the store:

- **Each record's kind, name, timestamp and flags stay plain**, because the
  machines need them to compare and copy their stores. The names include
  node IDs, container names and setting names.
- **A few records keep their values plain:**
  - the machines' own records: names, host names, public keys, priority,
    state and facts, but no secrets. A machine reads them before it holds
    the data key;
  - each machine's copy of the data key, which is already encrypted to that
    machine's own key;
  - the setting that names the current data key, which holds the key's ID,
    not the key.
- **Every other value is encrypted** with the data key
  (XChaCha20-Poly1305), as a machine writes it to its own copy.
- **A machine sends its values to the others as plain values**, inside the
  cluster's TLS. Secrets are the exception: they stay encrypted with the
  data key from end to end. Containers' secret values aren't in the store
  at all (see "Containers' secrets" below).
- **Plain values from before are removed from the file.** A store written
  by a version that kept it plain holds plain values, and so does the copy
  of a machine whose Store CA box was just turned on, until its copy of the
  data key arrives. Once the machine holds the key, it encrypts its copy in
  place, then rewrites the file, because the database keeps old values in
  its free space until it reuses it. On an SD card or SSD the old file can
  stay readable until the drive reuses the space (see "Deleting isn't
  erasing" below).
- **Going back to an older version isn't supported** once a machine has
  encrypted its store. Versions that kept the store plain don't know which
  values are encrypted: they take an encrypted value for a plain one, so
  they may fail on it or misread it, and could send it to other machines as
  if it were plain. Older versions also refuse records that this one
  writes: the assignments that say which machines run each container, the
  trimmed records of removed machines, and container definitions that use
  `Copies=`.

Homestead doesn't encrypt disks. If a machine could be stolen or lost, and
it has Store CA on, encrypt its disk, or turn Store CA off.

## Containers' secrets

A container gets a secret's value, through a `Secret=` line, as an
environment variable or as a read-only file.

- **The value is sealed in a Cluster folder**, `kv`, which the services
  keep on each machine with Store CA on: one file per value, named by a
  random ID, and sealed with a key derived from the data key. The secret's
  record in the store keeps the ID, not the value. The services hold only
  the sealed files, never a key.
- **No machine keeps a value.** A machine with Store CA on reads it from
  `kv` each time it needs it. A machine with Store CA off asks one with
  Store CA on, inside the cluster's TLS, each time, and gets only the
  values of secrets its own containers name. It never gets the cluster's
  own secrets.
- **For a variable, Podman asks for the value at each start.** The Podman
  secret Homestead makes holds no value: Podman runs
  `homestead secret-value`, which asks the machine's daemon on its local
  socket, which only the `homestead` account and root can open.
- **In the container, a variable's value is in the environment**, which
  the container, and the `homestead` account and root on that machine, can
  read.
- **Podman writes a variable's value to disk while the container runs.** The
  running container's `config.json`, under the account's Podman storage,
  holds it until the container stops. Podman 4.9's `podman inspect` shows
  it too; 5.4's doesn't.
- **A file secret's value is in a RAM folder** of the `homestead` account
  (`$XDG_RUNTIME_DIR/homestead/secrets/<container>/`) from just before its
  container starts until it stops, when the folder is deleted: by systemd,
  or by Homestead where the container's definition no longer names it. Podman
  never holds it. RAM can go to swap. The file is read-only in the container,
  and owned by the user the container runs as.
- **Failure reports blank values.** In the lines a failed container wrote,
  each value of its secrets shows as `••••`, but not a value it printed
  encoded, as in base64. In a file of several lines, a line of fewer than 8
  characters other than white space is not blanked. The machine gets the
  values once for each failed run, blanks the lines as it reads them, and
  keeps only the blanked lines.
  While it can't get a value, or gets a newer one than its list names, the
  report shows only systemd's result.

## Removing a machine

- **If it is online:** it stops its containers, and deletes its keys, its
  certificates, its copy of the store, and its services' volume with its
  copies of the Cluster folders.
- **If it is offline:** it does the same when it comes back and the
  cluster refuses it.
- **The cluster forgets the machine, but not its keys.** It keeps only the
  machine's ID, its three public keys (its certificate key, the key the data
  key is encrypted to for it, and its web key) and when it was removed. It
  refuses those keys for good, so a machine that joins again does so as a
  new machine, with new keys.
- **Deleting isn't erasing.** On an SD card or SSD, deleted data stays
  readable until the drive reuses the space. Disk encryption is what
  protects a machine you no longer have.

## What Homestead does not protect against yet

- **The daemon is not root, but it holds the cluster, and it can have root
  run a few fixed jobs.** It runs as the `homestead` account (`_homestead`
  on macOS). An attacker who takes it over gets that account's files and
  containers, and the cluster's data and secrets on machines with Store CA
  on. Through `homestead-fix` (below), root will also do its jobs for
  them. One of those jobs gives the account write access to any folder
  outside the system's own, users' home folders included.

  Another installs a release of Homestead that the daemon downloaded, but
  only one signed with Homestead's release key.

  **Treat a daemon that has been taken over as root on most machines.**
  These are its ways up:
  - a user's home folder, through `~/.ssh` for example, gives that
    user's account, and with it whatever that user may do with sudo.
    Raspberry Pi OS's first user has sudo without a password;
  - `/srv`, `/home`, a second disk, or any other folder outside the
    system's own may hold programs or settings that root runs.

  What it can't do is have root run a command that isn't one of the
  helper's own jobs, or write the system's own folders directly.
- **A container definition gets a user namespace, not root.** Each
  container runs in a user namespace of its own, with neither root nor the
  account's files. Homestead refuses the container settings that would
  break out of it, and names the setting and its line in the error. Still,
  anyone who can save a container can run software on every machine as the
  account, and use the machine's network. Give the admin password, or a
  read-write token, only to people you trust with that.
- **A network folder exposes everything in its folder.** A network folder is
  a folder on one machine. Every container that uses it, on any machine, can
  read and write whatever the `homestead` account can reach in that folder,
  as that account. A read-only network folder is enforced by the machine
  that serves it, which refuses every change, not only by the mount. A
  container can also mount a writable network folder read-only
  (`NetworkFolder=<network folder ID>:<path>:ro`): only that mount enforces
  it, and it holds because Homestead refuses the settings that would let the
  container remount it, such as `AddCapability=`. Homestead refuses a
  network folder that is, holds, or lies inside the folder where it keeps
  its own files, or /dev. It compares folders by what they are on disk, so
  no other path to one gets round this: a symbolic link, another case of the
  name, or a Mac's firmlink. It checks a network folder when the network
  folder is saved and each time a session opens, and the session serves the
  folder it checked. It never makes a file in a network folder setuid or
  setgid. The API's `NetworkFoldersService/Browse` shows anyone who can save a
  network folder the names of the folders, and links to folders, in any
  folder the `homestead` account can read on that machine, and whether it
  can read and write each; it reads no file.
- **The sizes of a Cluster folder's changes show through the encryption.**
  The changes a container makes in a Cluster folder go to the other
  machines compressed, inside the cluster's TLS, and compression makes
  their sizes depend on what they hold. Someone who can both write chosen
  data into that folder and watch the network could learn some of the
  folder's other content from the sizes. Homestead accepts this for a home
  cluster.
- **A `Volume=` source can change after its check.** Each machine checks
  the sources of `Volume=` and `Mount=` by the same rule on each pass,
  every 10 seconds, but Podman binds the source by its path later. A
  source changed into a link after the check is not caught, so never give
  a container write access to any folder on the path to another
  container's `Volume=` source.
- **A kernel bug could lead to root.** A bug in the kernel's user
  namespaces would let a container reach root. Every rootless container
  system shares this risk.
- **Container definitions are plain outside the store.** Each machine's
  quadlet files, and Podman's own state, keep the definitions of the
  containers it runs, `Environment=` values included, readable on its disk.
- **Browsers don't trust the page's certificate.** It comes from the
  cluster's own CA, so your browser warns you the first time.
- **Some fixes need root, and Homestead runs them itself.** Each machine
  has `homestead-fix`, a small program that runs as root (setuid).
  - **Where it lives:** `/usr/local/libexec/homestead-fix` on Linux, and
    `/Library/PrivilegedHelperTools/homestead-fix` on macOS.
    - Install refuses to put it there unless root alone can change that
      folder and every folder above it.
    - Install writes a fresh copy each time.
    - Uninstall takes away its setuid bit.
  - **Who can start it:** only root and the `homestead` account. Install
    makes it owned by root, with group `homestead` (on macOS, the
    `_homestead` account's group) and mode 4750.
  - **When it runs:** when a machine's Doctor shows a fix that needs root,
    that machine's daemon runs it once. It runs again only when the
    problems change, or the daemon restarts.
  - **Its jobs, and only these:**
    - installing Podman, uidmap and acl;
    - lowering the port limit;
    - giving containers their devices:
      - udev rules that give the device group access;
      - NVIDIA's CDI spec in `/etc/cdi`;
      - turning on SELinux's container device booleans, which hold for
        every container on the machine;
    - write access to the folders of the machine's writable network folders;
    - on ZFS, setting the dataset's `acltype` to POSIX ACLs. This holds for
      the whole dataset, not just the network folder;
    - installing a release that the daemon put in the folder `update` of its
      data directory. While a release is there, it does none of the others.
  - **How it starts:** it builds every command in its own code. It takes no
    arguments.
    - It replaces its environment before it does anything.
    - It drops the caller's groups and terminal.
    - It resets the limits the caller could have lowered.
    - It keeps the caller's open files from the commands it runs.
  - **The daemon's data is checked first:**
    - port numbers only if each is a whole number from 1 to 1023;
    - devices only if Homestead can share them;
    - folders only once it has opened and checked each itself. It never
      opens up one of the system's folders (such as /etc, /usr, /var,
      /opt, or a Mac's /Library and /private), a folder inside one, or one
      that holds one. Nor does it open Homestead's own folder or /dev.
      Each is told by what it is on disk, not by its path.
  - **How it installs a release:** it trusts nothing in that folder, which
    the daemon can change at any time.
    - Each release has a manifest, `release.json`, with the checksum of every
      archive, signed with ML-DSA-65. The public key is built into
      `homestead-fix`. The private key is on the maintainer's Mac, not on
      GitHub.
    - The maintainer's Mac builds what it signs, from a commit that is tagged
      there. It uses nothing that GitHub built. So someone who takes over the
      GitHub account can't have their programs signed. This doesn't protect
      against:
      - a malicious commit, or dependency, that the maintainer takes in and
        tags;
      - someone who takes over that Mac;
      - `install.sh`, for a first install or an update by hand. It comes from
        GitHub, and checks the archive only against the release's
        `SHA256SUMS`, which does too.
    - It does nothing until the manifest's signature holds.
    - It copies the archive to its own folder, which only root can enter, and
      checks and unpacks that copy. It follows no link.
    - It refuses a release older than the one installed. A daemon taken over
      can still choose any newer signed one, a pre-release included.
    - The new release's own `homestead install` puts the programs in place. It
      compares the versions again just before, under a lock that every
      `homestead install` takes. So a helper that the daemon holds up can't put
      an old release over one that a person installed meanwhile. Nothing of the
      daemon's is read or waited for under that lock, so the daemon can't keep
      a person from installing.
      - Copying programs to `/usr/local/bin` by hand takes no lock, nor does
        the installer of v0.1.0 or v0.1.1.
    - It replaces an installed program that is damaged, as by a power cut: one
      whose file it read, and whose content gives no version. The helper's own
      version still sets the oldest release it takes.
    - If an installed program can't be opened or read, it installs nothing. The
      program may be a newer release, and a daemon taken over can cause such a
      failure, as by filling the system's table of open files.
    - A machine of the cluster that lies can hold an update up, stop it, or pass
      for updated; with Store CA on, it can start one too. It can't have another
      machine install a release that isn't signed, or one older than that
      machine's.
    - It refuses a machine whose service runs a program outside
      `/usr/local/bin`, or where an account other than root can change that
      folder.
  - **How it grants:** through the open folder, never by path:
    - each folder and file in it is opened in the one above it;
    - a symbolic link is never followed;
    - a file with more than one link is left alone;
    - another filesystem or mount inside is never entered.
  - **A grant can widen another account's access.** On Linux, granting
    raises a file's ACL mask. Another account's named entry that the mask
    held back then gets its full rights.
  - **So** anyone who can save a network folder can have any other folder on a
    machine opened to the `homestead` account, users' home folders
    included.
  - **It takes back what nothing needs any more.**
    - **Network folder access:** when a network folder is deleted, made
      read-only or moved, its folder loses the `homestead` account's ACL
      entries, through the same safe walk. Other accounts' access to the
      files there neither grows nor shrinks.
      - On Linux, the revoke also removes the default entries the grant
        gave the folder's owner and group, including any set the same by
        hand. When no other account's or group's default entry is left,
        new files there go back to following the umask.
    - **The port limit:** when no container needs a port below 1024, the
      limit goes back to 1024, or to the value another sysctl.d file
      sets.
    - **The record:** root keeps the list of folders it opened up, in a
      folder only root can read: `/var/lib/homestead-fix`, or
      `/var/db/homestead-fix` on macOS.
      - A folder goes on the list before it is opened up, so a run that
        is cut short still leaves it there.
      - A daemon taken over can't hide a grant from it.
      - A folder leaves the list only once its access is taken back, or
        it no longer exists.
    - **What stays:**
      - installed packages, and a ZFS dataset's `acltype`;
      - on the folders above a network folder still in use inside a removed
        one, the account's right to pass through;
      - inside a removed network folder, the account's entries on files
        with more than one link and in mounts inside the folder, which
        the walk leaves alone both ways.
  - **By hand:** `sudo homestead fix` runs the same jobs, showing each
    command and asking first.
- **A container that asks for a port below the machine's limit waits.** It
  waits until `homestead-fix` lowers the limit
  (`net.ipv4.ip_unprivileged_port_start` on Linux), which the machine's
  daemon has it do on its own. The machine's other containers keep
  running meanwhile.
- **Finding machines on the network is open.** Homestead announces itself
  on your local network, so anyone there can see that it runs.

## Running Homestead more safely today

- Set the admin password as soon as the first machine is up.
- Keep ports 7443 and 7422 on a network you trust. Don't expose them to
  the internet.
- Turn Store CA off for machines that could be stolen, or that you trust
  less.
- Encrypt the disks of the machines with Store CA on, where you can.
- Guard the admin password as you would root on every machine in the
  cluster. Whoever has it can run software on each machine as the
  `homestead` account, and open any folder outside the system's own to
  that account. That includes users' home folders, and through them those
  users' sudo. Raspberry Pi OS's first user has sudo without a password.
