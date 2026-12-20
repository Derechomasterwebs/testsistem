#!/bin/sh
set -e

if ! getent group testserver >/dev/null 2>&1; then
  if command -v groupadd >/dev/null 2>&1; then
    groupadd --system testserver
  else
    addgroup --system testserver
  fi
fi

if ! id -u testserver >/dev/null 2>&1; then
  if command -v useradd >/dev/null 2>&1; then
    useradd --system --gid testserver --home-dir /var/lib/testserver --no-create-home --shell /usr/sbin/nologin testserver
  else
    adduser --system --ingroup testserver --home /var/lib/testserver --no-create-home --shell /usr/sbin/nologin testserver
  fi
fi

mkdir -p /var/lib/testserver/cache/pdf /var/lib/testserver/uploads
chown -R testserver:testserver /var/lib/testserver
chmod 750 /var/lib/testserver

if [ -f /etc/testserver/testserver.env ]; then
  chown root:testserver /etc/testserver/testserver.env
  chmod 640 /etc/testserver/testserver.env
fi

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
  systemctl enable testserver.service || true
  systemctl restart testserver.service || true
fi
