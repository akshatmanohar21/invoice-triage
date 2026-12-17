#!/usr/bin/env bash
# The 90-second demo (docs/DEMO_SCRIPT.md). Run it, then click along; press Enter for each beat.
# Start clean first: docker compose run --rm app /seed
set -euo pipefail
BASE=${BASE:-http://localhost:8000}
EVENT="$(dirname "$0")/events/invoice-1002.json"

beat() { printf '\n[%s] %s\n' "$1" "$2"; if [ -t 0 ]; then read -r -p "    Enter for the next beat... " _; fi; }
replay() {
  curl -s -X POST "$BASE/webhooks/erp" -H 'Content-Type: application/json' \
    -H 'X-Event-Id: evt-inv-1002' --data @"$EVENT"; echo
}

beat 0:00 "Open $BASE/ . Four blocked, ₹5,87,640 at stake, two matched. These four are the whole job."
beat 0:10 "Open INV-1002. Two GRNs, one delivery note (DN-771), 1,000 receipted against a PO for 500. One reason, one action."
beat 0:25 "Click 'Void GRN-1042 and re-match'. The invoice turns matched; the audit trail shows the void and the re-match."
beat 0:40 "Back to the queue, open INV-1005. ₹250 a unit, ₹15,000 variance. Click 'Dispute ₹15,000 with Sundar Metals'. Nothing is paid."
beat 0:55 "Open INV-1004. 480 of 1,200 received. Click 'Approve 480 of 1,200, open backorder for 720'. Approved amount and backorder appear."
beat 1:10 "Replaying the INV-1002 event twice from the terminal. Both answers should be 'duplicate', actions_taken 0."
replay
replay
echo "    Refresh the queue: nothing changed. The audit trail shows the replay was seen and ignored."
beat 1:25 "Open $BASE/audit . Who, what, when, why, before and after, on one page. That is the answer an auditor asks for."
echo "Done. To run it again from scratch: docker compose run --rm app /seed"
