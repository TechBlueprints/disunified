#!/bin/sh
# disunified-leave: the platform's reboot pre-check, installed by the
# disunified bridge's sonic driver (docs/drivers/sonic.md 11.47); the driver
# replaces only a file that carries this marker line.
#
# SONiC's reboot script runs this before it asks syncd to shut the chip
# down. Every front-panel port goes down in the chip first, so each far end
# sees its link drop while this switch still has its software, as at a
# power-off; a detached chip keeps its ports up. A non-zero status here
# aborts the reboot, so this always exits 0. fast-reboot, warm-reboot and
# express-reboot call it with their name and keep forwarding on purpose:
# nothing is done for them.
L2D=/usr/local/sbin/disunified-l2d
PY=/usr/bin/python3
case "${1:-}" in
*fast*|*warm*|*express*)
    logger -t disunified-l2d "leave: $1 keeps forwarding on purpose: the ports stay up" 2>/dev/null
    exit 0
    ;;
esac
# An older l2d (a bridge rolled back) has no --leave and would run as a
# second daemon until the timeout: only an l2d that has it is run.
if [ -f "$L2D" ] && grep -q "^def leave_main" "$L2D"; then
    timeout 20 "$PY" "$L2D" --leave reboot </dev/null >/dev/null 2>&1
fi
exit 0
