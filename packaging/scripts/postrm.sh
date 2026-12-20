#!/bin/sh
set -e

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
fi

if [ "$1" = "purge" ]; then
  rm -rf /etc/testserver
  # Los datos persistentes en /var/lib/testserver se conservan salvo borrado manual.
fi
