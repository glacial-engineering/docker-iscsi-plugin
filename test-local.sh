#!/bin/bash
# Test script for docker-iscsi-plugin on local box
# This script builds, installs, and tests the plugin locally

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

# Configuration
BINARY="/usr/local/bin/docker-iscsi-plugin"
SOCKET="/run/libplugins/docker-iscsi/exec.sock"
STATE_FILE="/var/lib/docker-iscsi-plugin/state.json"
MOUNT_BASE="/var/lib/docker-volumes/docker-iscsi"

# iSCSI target configuration (edit these)
# The author uses a Synology NAS; adjust portal and IQN for your target.
ISCSI_PORTAL="192.168.10.10:3260"
ISCSI_IQN="iqn.2025-10.com.example:target-1.lun-1"  # Replace with your target IQN
FS_TYPE="${FS_TYPE:-ext4}"  # Set via env var: FS_TYPE=btrfs ./test-local.sh

echo "=== Building plugin ==="
go build -ldflags="-s -w" -o docker-iscsi-plugin .

echo "=== Installing plugin ==="
sudo cp docker-iscsi-plugin "$BINARY"
sudo chmod +x "$BINARY"

echo "=== Creating required directories ==="
sudo mkdir -p /run/libplugins/docker-iscsi
sudo mkdir -p /var/lib/docker-iscsi-plugin
sudo mkdir -p "$MOUNT_BASE"

echo "=== Installing systemd unit ==="
sudo cp systemd/docker-iscsi-plugin.service /etc/systemd/system/
sudo systemctl daemon-reload

echo "=== Starting plugin ==="
sudo systemctl restart docker-iscsi-plugin
sleep 2

echo "=== Checking plugin status ==="
sudo systemctl status docker-iscsi-plugin --no-pager

echo "=== Testing plugin API ==="

# Test _ping
echo "Testing _ping..."
curl --unix-socket "$SOCKET" http://localhost/_ping

# Test _proto
echo ""
echo "Testing _proto..."
curl --unix-socket "$SOCKET" http://localhost/_proto

# Test /Plugin.Activate
echo ""
echo "Testing /Plugin.Activate..."
curl --unix-socket "$SOCKET" http://localhost/Plugin.Activate

# Test /VolumeDriver.Capabilities
echo ""
echo "Testing /VolumeDriver.Capabilities..."
curl --unix-socket "$SOCKET" http://localhost/VolumeDriver.Capabilities

echo ""
echo "=== Testing volume operations ==="

# Create a test volume
echo "Creating test volume..."
curl --unix-socket "$SOCKET" \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"Name\":\"test-iscsi-vol\",\"Opts\":{\"portal\":\"$ISCSI_PORTAL\",\"iqn\":\"$ISCSI_IQN\",\"fs_type\":\"$FS_TYPE\"}}" \
  http://localhost/VolumeDriver.Create

# Get volume info
echo ""
echo "Getting volume info..."
curl --unix-socket "$SOCKET" \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"Name\":\"test-iscsi-vol\"}" \
  http://localhost/VolumeDriver.Get

# Mount volume
echo ""
echo "Mounting volume..."
MOUNT_RESPONSE=$(curl --unix-socket "$SOCKET" \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"Name\":\"test-iscsi-vol\"}" \
  http://localhost/VolumeDriver.Mount)
echo "$MOUNT_RESPONSE"

MOUNTPOINT=$(echo "$MOUNT_RESPONSE" | grep -o '"Mountpoint":"[^"]*"' | cut -d'"' -f4)
echo "Mountpoint: $MOUNTPOINT"

if [ -n "$MOUNTPOINT" ] && [ -d "$MOUNTPOINT" ]; then
    echo "=== Checking mount ==="
    df -h "$MOUNTPOINT"
    ls -la "$MOUNTPOINT"
    
    echo "=== Testing write ==="
    sudo touch "$MOUNTPOINT/test-write"
    sudo rm "$MOUNTPOINT/test-write"
    echo "Write test successful"
fi

# Unmount volume
echo ""
echo "Unmounting volume..."
curl --unix-socket "$SOCKET" \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"Name\":\"test-iscsi-vol\"}" \
  http://localhost/VolumeDriver.Unmount

# Remove volume
echo ""
echo "Removing volume..."
curl --unix-socket "$SOCKET" \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"Name\":\"test-iscsi-vol\"}" \
  http://localhost/VolumeDriver.Remove

echo ""
echo "=== Test complete ==="
echo "Check logs with: sudo journalctl -u docker-iscsi-plugin -f"
