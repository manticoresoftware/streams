#!/bin/bash

if [ -f "/tmp/probe.lock" ]; then
  echo "Probe lock file exist. Skip probe"
  exit 0
fi

# Keep the container alive during an explicit safe-bootstrap wait. A stale
# marker alone never makes the probe pass; the supervised process must be live.
if [ -s /tmp/manticore-bootstrap-wait.pid ]; then
  waiting_pid=$(cat /tmp/manticore-bootstrap-wait.pid)
  if [[ $waiting_pid =~ ^[1-9][0-9]*$ ]] &&
      [[ $(supervisorctl pid searchd_replica 2>/dev/null) == "$waiting_pid" ]] &&
      kill -0 "$waiting_pid" 2>/dev/null; then
    exit 0
  fi
fi

if /usr/bin/searchd --status | grep _indexes: | grep pq | grep tests; then
    exit 0
  else
    exit 1
fi
