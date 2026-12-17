#!/usr/bin/env python3
"""Make an SD card for a Homestead test node: Raspberry Pi OS Lite on a Raspberry Pi.

Seeds cloud-init into a copy of the image named in scripts/pi-card.toml, writes it
to DEVICE (a whole SD card, such as /dev/disk9; see `diskutil list external
physical`), reads the card back to verify it, and ejects it. On first boot the node
names itself HOSTNAME, joins the Wi-Fi network and allows one login: the configured
user, by SSH key only, with passwordless sudo. It answers at HOSTNAME.local a few
minutes after power-on.

macOS asks for your password once per card in a system dialog from authopen,
Apple's privileged file opener (the route Raspberry Pi Imager takes), so the
script needs no sudo.

The seed is what Raspberry Pi Imager 2.0 writes for cloud-init images, minus the
desktop options. As with Imager, the Wi-Fi password is stored in plain text on the
card's boot partition.
"""

from __future__ import annotations

import sys

if sys.version_info < (3, 11):
    sys.exit("pi-card: needs Python 3.11 or newer (for tomllib)")

import argparse
import hashlib
import json
import lzma
import os
import plistlib
import re
import socket
import subprocess
import tempfile
import time
import tomllib
from dataclasses import dataclass
from pathlib import Path

SETTINGS = Path(__file__).resolve().with_name("pi-card.toml")
SETTINGS_EXAMPLE = SETTINGS.with_name("pi-card.example.toml")

SD_MAX_BYTES = 1024**4  # nothing bigger than 1 TiB is an SD card for our purposes
BLOCK = 4096  # raw-device I/O must be whole blocks; 4 KiB suits every card
CHUNK = 4 << 20
PROGRESS_EVERY = 512 << 20
AUTHOPEN = "/usr/libexec/authopen"
ZONEINFO = Path("/usr/share/zoneinfo")

HOSTNAME_RE = re.compile(r"[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?")
USER_RE = re.compile(r"[a-z_][a-z0-9_-]{0,31}")
COUNTRY_RE = re.compile(r"[A-Z]{2}")
PUBLIC_KEY_RE = re.compile(r"(ssh-|ecdsa-|sk-)\S+ \S+( .*)?")
PASSPHRASE_RE = re.compile(r"[\x20-\x7e]{8,63}")  # WPA2: 8-63 printable ASCII
RAW_PSK_RE = re.compile(r"[0-9a-fA-F]{64}")  # or the 64-hex-digit key itself


class CardError(Exception):
    pass


@dataclass(frozen=True)
class Settings:
    image: Path
    user: str
    ssh_keys: tuple[str, ...]
    timezone: str
    wifi_ssid: str
    wifi_password: str
    wifi_country: str


def _run(*args: str) -> bytes:
    """Run a command; its stdout, or a CardError carrying its stderr."""
    result = subprocess.run(args, capture_output=True)
    if result.returncode != 0:
        detail = (result.stderr or result.stdout).decode(errors="replace").strip()
        raise CardError(f"{' '.join(args)} failed (exit {result.returncode}): {detail}")
    return result.stdout


# --- settings -----------------------------------------------------------------


def load_settings(path: Path) -> Settings:
    if not path.is_file():
        raise CardError(f"{path} not found; copy {SETTINGS_EXAMPLE} to it and edit")
    with path.open("rb") as f:
        raw = tomllib.load(f)
    _expect_keys(raw, {"image", "user", "ssh_key", "timezone", "wifi"}, path.name)
    wifi = raw["wifi"]
    if not isinstance(wifi, dict):
        raise CardError(f"{path.name}: wifi must be a [wifi] table")
    _expect_keys(wifi, {"ssid", "password", "country"}, f"{path.name} [wifi]")
    for table, name in [(raw, "image"), (raw, "user"), (raw, "ssh_key"), (raw, "timezone"),
                        (wifi, "ssid"), (wifi, "password"), (wifi, "country")]:
        if not isinstance(table[name], str):
            raise CardError(f"{path.name}: {name} must be a string")

    image = Path(raw["image"]).expanduser()
    if not image.name.endswith(".img.xz"):
        raise CardError(f"image {image} is not a .img.xz")
    if not image.is_file():
        raise CardError(f"image {image} not found")
    if not USER_RE.fullmatch(raw["user"]):
        raise CardError(f"user {raw['user']!r} is not a valid Linux user name")
    if not (ZONEINFO / raw["timezone"]).is_file():
        raise CardError(f"timezone {raw['timezone']!r} is not in {ZONEINFO}")
    if not 1 <= len(wifi["ssid"].encode()) <= 32:
        raise CardError("wifi ssid must be 1 to 32 bytes")
    if not (PASSPHRASE_RE.fullmatch(wifi["password"]) or RAW_PSK_RE.fullmatch(wifi["password"])):
        raise CardError("wifi password must be 8 to 63 printable ASCII characters, or 64 hex digits")
    if not COUNTRY_RE.fullmatch(wifi["country"]):
        raise CardError(f"wifi country {wifi['country']!r} must be a two-letter code such as US")

    return Settings(
        image=image,
        user=raw["user"],
        ssh_keys=_public_keys(Path(raw["ssh_key"]).expanduser()),
        timezone=raw["timezone"],
        wifi_ssid=wifi["ssid"],
        wifi_password=wifi["password"],
        wifi_country=wifi["country"],
    )


def _expect_keys(table: dict, expected: set[str], where: str) -> None:
    missing = expected - table.keys()
    unknown = table.keys() - expected
    if missing:
        raise CardError(f"{where}: missing {', '.join(sorted(missing))}")
    if unknown:
        raise CardError(f"{where}: unknown {', '.join(sorted(unknown))}")


def _public_keys(path: Path) -> tuple[str, ...]:
    if not path.is_file():
        raise CardError(f"ssh_key {path} not found")
    text = path.read_text()
    if "PRIVATE KEY" in text:
        raise CardError(f"ssh_key {path} is a private key; name the .pub file")
    keys = tuple(line.strip() for line in text.splitlines() if line.strip() and not line.startswith("#"))
    if not keys:
        raise CardError(f"ssh_key {path} holds no keys")
    for key in keys:
        if not PUBLIC_KEY_RE.fullmatch(key):
            raise CardError(f"ssh_key {path}: not an OpenSSH public key: {key[:40]}...")
    return keys


def check_hostname(hostname: str) -> None:
    if not HOSTNAME_RE.fullmatch(hostname):
        raise CardError(f"hostname {hostname!r} must be lowercase letters, digits and inner hyphens, at most 63")


def verify_image(image: Path) -> None:
    """Check image against the .sha256 file Raspberry Pi publishes beside it."""
    sums = image.with_name(image.name + ".sha256")
    if not sums.is_file():
        raise CardError(f"{sums} not found; download it with the image")
    expected = sums.read_text().split()[0].lower()
    digest = hashlib.sha256()
    with image.open("rb") as f:
        while chunk := f.read(CHUNK):
            digest.update(chunk)
    if digest.hexdigest() != expected:
        raise CardError(f"{image.name} does not match {sums.name}; download it again")


# --- the seed -----------------------------------------------------------------


def _q(value: str) -> str:
    """A YAML double-quoted scalar: a JSON string is one, escapes included."""
    return json.dumps(value, ensure_ascii=False)


def render_user_data(hostname: str, s: Settings) -> str:
    keys = "".join(f"    - {_q(key)}\n" for key in s.ssh_keys)
    return f"""#cloud-config
# Homestead test node {hostname}, seeded by homestead/scripts/pi-card.py.
hostname: {_q(hostname)}
manage_etc_hosts: true
timezone: {_q(s.timezone)}
# Raspberry Pi OS renames its placeholder user, pi, to this one, keeping its groups.
user:
  name: {_q(s.user)}
  lock_passwd: true
  ssh_authorized_keys:
{keys}  sudo: ALL=(ALL) NOPASSWD:ALL
ssh_pwauth: false
runcmd:
  - [systemctl, enable, --now, ssh]
  # Raspberry Pi OS starts with Wi-Fi blocked; unblock it now and for later boots.
  - [rfkill, unblock, wifi]
  - for f in /var/lib/systemd/rfkill/*:wlan; do echo 0 > "$f"; done
"""


def render_network_config(hostname: str, s: Settings) -> str:
    return f"""# Wi-Fi for Homestead test node {hostname}, seeded by homestead/scripts/pi-card.py.
network:
  version: 2
  wifis:
    wlan0:
      dhcp4: true
      optional: true
      regulatory-domain: {_q(s.wifi_country)}
      access-points:
        {_q(s.wifi_ssid)}:
          password: {_q(s.wifi_password)}
"""


def render_meta_data(hostname: str) -> str:
    # dsmode local, as the stock stub has it: cloud-init acts on the seed before networking.
    return f"dsmode: local\ninstance-id: homestead-{hostname}\n"


def seed(bootfs: Path, hostname: str, s: Settings) -> None:
    """Replace the stock cloud-init stubs on a Raspberry Pi OS boot partition with ours."""
    for name in ("config.txt", "cmdline.txt", "user-data", "network-config", "meta-data"):
        if not (bootfs / name).is_file():
            raise CardError(f"image has no {name} on its boot partition; is it Raspberry Pi OS Trixie or later?")
    (bootfs / "user-data").write_text(render_user_data(hostname, s), encoding="utf-8")
    (bootfs / "network-config").write_text(render_network_config(hostname, s), encoding="utf-8")
    (bootfs / "meta-data").write_text(render_meta_data(hostname), encoding="utf-8")
    # Spotlight skips a volume with this file at its root. Without it, macOS indexes the
    # card's boot partition the moment the card mounts, and that holds off the eject.
    (bootfs / ".metadata_never_index").touch()


# --- the image ----------------------------------------------------------------


def decompress(image_xz: Path, dest: Path) -> None:
    with lzma.open(image_xz, "rb") as src, dest.open("wb") as out:
        while chunk := src.read(CHUNK):
            out.write(chunk)


def seed_image(image: Path, mountpoint: Path, hostname: str, s: Settings) -> None:
    """Attach image, mount its boot partition out of Finder's and Spotlight's sight, and seed it."""
    entities = plistlib.loads(_run("diskutil", "image", "attach", "--noMount", "--plist", str(image)))["system-entities"]
    disk = entities[0]["dev-entry"]  # attach lists the whole disk first, then its partitions
    try:
        fat = [e["dev-entry"] for e in entities if e.get("filesystem-type") == "msdos"]
        if len(fat) != 1:
            raise CardError(f"expected one FAT boot partition in {image.name}, found {fat or 'none'}")
        mountpoint.mkdir()
        _run("diskutil", "mount", "-mountOptions", "nobrowse", "-mountPoint", str(mountpoint), fat[0])
        seed(mountpoint, hostname, s)
    finally:
        _run("diskutil", "eject", disk)


# --- the card -----------------------------------------------------------------


def disk_info(device: str) -> dict:
    return plistlib.loads(_run("diskutil", "info", "-plist", device))


def check_target(device: str, info: dict) -> None:
    """Refuse anything but a whole, external, removable, SD-card-sized disk."""
    if not re.fullmatch(r"/dev/disk\d+", device):
        raise CardError(f"{device}: expected a whole disk such as /dev/disk9")
    if not info.get("WholeDisk"):
        raise CardError(f"{device} is not a whole disk")
    if info.get("Internal") or not info.get("RemovableMediaOrExternalDevice"):
        raise CardError(f"{device} is an internal disk; refusing to write it")
    if info["TotalSize"] > SD_MAX_BYTES:
        raise CardError(f"{device} is {info['TotalSize'] / 1e9:.0f} GB, too big to be an SD card")


def open_device(path: str) -> int:
    """Open path read/write through authopen's -stdoutpipe protocol; return the descriptor it sends."""
    ours, theirs = socket.socketpair()
    with ours, theirs:
        proc = subprocess.Popen([AUTHOPEN, "-stdoutpipe", "-o", str(os.O_RDWR), path],
                                stdout=theirs, stderr=subprocess.PIPE)
        theirs.close()
        _, fds, _, _ = socket.recv_fds(ours, 1, 1)
    _, stderr = proc.communicate()
    if not fds:
        reason = stderr.decode(errors="replace").strip() or "authorization was not granted"
        raise CardError(f"could not open {path} (authopen exit {proc.returncode}): {reason}")
    return fds[0]


def write_image(image: Path, fd: int) -> tuple[str, int]:
    """Copy image onto fd from offset 0, padded to whole blocks. Returns (sha256, bytes written)."""
    digest = hashlib.sha256()
    written = 0
    started = time.monotonic()
    os.lseek(fd, 0, os.SEEK_SET)
    with image.open("rb") as src:
        while chunk := src.read(CHUNK):
            chunk += bytes(-len(chunk) % BLOCK)
            digest.update(chunk)
            view = memoryview(chunk)
            try:
                while view:
                    view = view[os.write(fd, view):]
            except OSError as e:
                raise CardError(f"write failed after {written / 1e9:.2f} GB: {e.strerror}") from e
            written += len(chunk)
            if written % PROGRESS_EVERY < len(chunk):
                _progress("written", written, started)
    return digest.hexdigest(), written


def read_back(fd: int, length: int) -> str:
    """sha256 of the first length bytes of fd."""
    digest = hashlib.sha256()
    started = time.monotonic()
    os.lseek(fd, 0, os.SEEK_SET)
    done = 0
    while done < length:
        chunk = os.read(fd, min(CHUNK, length - done))
        if not chunk:
            raise CardError(f"read back only {done} of {length} bytes")
        digest.update(chunk)
        done += len(chunk)
        if done % PROGRESS_EVERY < len(chunk):
            _progress("verified", done, started)
    return digest.hexdigest()


def _progress(what: str, done: int, started: float) -> None:
    rate = done / max(time.monotonic() - started, 1e-3)
    print(f"  {what} {done / 1e9:.1f} GB ({rate / 1e6:.0f} MB/s)", file=sys.stderr)


def write_card(image: Path, device: str, info: dict) -> None:
    """Write image to device and verify it by reading it back."""
    print(f"writing to {device} ({info['MediaName'].strip()}, {info['TotalSize'] / 1e9:.1f} GB)", file=sys.stderr)
    _run("diskutil", "unmountDisk", device)
    fd = open_device(device.replace("/dev/disk", "/dev/rdisk"))
    try:
        digest, written = write_image(image, fd)
        print("verifying", file=sys.stderr)
        if read_back(fd, written) != digest:
            raise CardError(f"{device}: data read back does not match what was written")
    finally:
        os.close(fd)


# --- main ---------------------------------------------------------------------


def make_card(device: str, hostname: str) -> None:
    # Everything that can be checked is checked before anything slow or destructive.
    check_hostname(hostname)
    settings = load_settings(SETTINGS)
    info = disk_info(device)
    check_target(device, info)
    verify_image(settings.image)

    with tempfile.TemporaryDirectory(prefix="pi-card-") as tmp:
        image = Path(tmp) / "card.img"
        print(f"preparing {settings.image.name} for {hostname}", file=sys.stderr)
        decompress(settings.image, image)
        seed_image(image, Path(tmp) / "bootfs", hostname, settings)
        write_card(image, device, info)
    _run("diskutil", "eject", device)
    print(f"{device}: card for {hostname} ready; boot it and log in with ssh {settings.user}@{hostname}.local")


def main() -> int:
    parser = argparse.ArgumentParser(prog="pi-card.py", description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("device", help="whole SD card, e.g. /dev/disk9 (see: diskutil list external physical)")
    parser.add_argument("hostname", help="the node's hostname, e.g. pi-garage")
    args = parser.parse_args()
    try:
        make_card(args.device, args.hostname)
    except CardError as e:
        print(f"pi-card: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
