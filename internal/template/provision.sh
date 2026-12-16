#!/bin/bash
# Turns a fresh Linux VM into an Amp orb template. Runs as root; safe to run again.
# Follows the image requirements in https://ampcode.com/docs/orbs/self-hosted#bring-your-own-image
set -euo pipefail

ORB_USER=user
# Where `amp orb bootstrap` installs the current Amp CLI. A current one here saves each new orb a
# 150 MB download, so `vmpal-orb template update` refreshes it.
AMP_HOME=/home/$ORB_USER/.amp
UNIT=/etc/systemd/system/amp-orb-bootstrap.service

log() { printf '\n==> %s\n' "$*"; }

# Background upgrades in every orb would fight the project's .agents/setup for the package lock.
log "Turning off automatic upgrades"
systemctl disable --now unattended-upgrades.service apt-daily.timer apt-daily-upgrade.timer \
	dnf-makecache.timer 2>/dev/null || true

log "Installing packages"
if command -v apt-get >/dev/null; then
	export DEBIAN_FRONTEND=noninteractive
	apt() { apt-get -o DPkg::Lock::Timeout=600 "$@"; }
	apt update -q
	apt upgrade -yq
	apt install -yq --no-install-recommends \
		bash coreutils util-linux ca-certificates sudo git curl gzip tar xz-utils unzip \
		tmux ripgrep openssh-client jq build-essential procps less
	# Recommended by Amp but not required: don't fail the template over them.
	apt install -yq --no-install-recommends nodejs npm || true
	apt install -yq --no-install-recommends gh || true
elif command -v dnf >/dev/null; then
	dnf upgrade -y
	dnf install -y bash coreutils util-linux ca-certificates sudo git curl gzip tar xz unzip \
		tmux ripgrep openssh-clients jq gcc gcc-c++ make procps-ng less
	dnf install -y nodejs npm || true
	dnf install -y gh || true
else
	echo "No apt-get or dnf: use an Ubuntu, Debian or Fedora VM" >&2
	exit 1
fi

log "Setting up the '$ORB_USER' user"
if ! id "$ORB_USER" >/dev/null 2>&1; then
	useradd --create-home --shell /bin/bash "$ORB_USER"
fi
getent group "$ORB_USER" >/dev/null || groupadd "$ORB_USER"
mkdir -p "/home/$ORB_USER"
chown "$ORB_USER:$ORB_USER" "/home/$ORB_USER"
printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$ORB_USER" > /etc/sudoers.d/90-amp-orb
chmod 0440 /etc/sudoers.d/90-amp-orb
visudo -cf /etc/sudoers.d/90-amp-orb >/dev/null

log "Installing the Amp CLI at /usr/local/bin/amp"
# Owned by the orb user so Amp can update itself.
mkdir -p "$AMP_HOME"
chown -R "$ORB_USER:$ORB_USER" "$AMP_HOME"
curl -fsSL https://ampcode.com/install.sh -o /tmp/amp-install.sh
sudo -u "$ORB_USER" -H env AMP_HOME="$AMP_HOME" bash /tmp/amp-install.sh
rm -f /tmp/amp-install.sh
ln -sfn "$AMP_HOME/bin/amp" /usr/local/bin/amp
rm -rf /opt/amp # where older templates kept it
/usr/local/bin/amp --version

log "Installing the amp orb bootstrap unit"
mkdir -p /etc/amp-orb
chmod 0700 /etc/amp-orb
cat > "$UNIT" <<EOF
[Unit]
Description=Amp orb bootstrap (started by vmpal-orb on spawn)
After=network-online.target
Wants=network-online.target
# A rejected token fails every time: give up after a while, Amp spawns again with a new one.
StartLimitIntervalSec=300
StartLimitBurst=10

[Service]
Type=simple
User=$ORB_USER
Group=$ORB_USER
WorkingDirectory=/home/$ORB_USER
Environment=HOME=/home/$ORB_USER
Environment=PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin
EnvironmentFile=/etc/amp-orb/env
ExecStart=/usr/local/bin/amp orb bootstrap
Restart=on-failure
RestartSec=5

# Not enabled: vmpal-orb starts it on each spawn, with that spawn's token.
EOF
systemctl daemon-reload

log "Preparing for cloning"
rm -f /etc/amp-orb/env
# Each clone makes its own machine ID at first boot, and so gets its own DHCP lease.
: > /etc/machine-id
if command -v apt-get >/dev/null; then apt-get clean; fi
sync

log "Template ready"
