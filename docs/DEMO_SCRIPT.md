# DEMO SCRIPT (90 seconds)

`scripts/demo.sh` walks these beats in this order, with a pause between them, so a person can follow it while clicking. Keep the script under forty lines of bash. It runs the two `curl` calls for the replay beat using `scripts/events/invoice-1002.json` and `X-Event-Id: evt-inv-1002`.

| Time | Beat |
|---|---|
| 0:00 | Open `/`. Read the headline: four blocked, ₹5,87,640 at stake, two matched. Say: most invoices match; these four are the whole job. |
| 0:10 | Click INV-1002. Read the headline sentence. Point at the evidence: two GRNs, the same delivery note DN-771, 1,000 receipted against a PO for 500. One reason, one action. |
| 0:25 | Click `Void GRN-1042 and re-match`. The invoice turns matched, the exception closes, and the audit trail shows the void, the reason and the re-match, each with an actor and a time. |
| 0:40 | Back to the queue, open INV-1005. Show the ₹250 per-unit delta and the ₹15,000 variance, and click `Dispute ₹15,000 with Sundar Metals`. Show the invoice is now disputed and nothing was paid. |
| 0:55 | Open INV-1004. Show 480 of 1,200 received, and click `Approve 480 of 1,200, open backorder for 720`. Show the approved amount drop to the received quantity and the backorder row appear. |
| 1:10 | Run the replay: post the same INV-1002 event with the same `X-Event-Id` twice, in the terminal. The second response is `duplicate` with `actions_taken: 0`. Refresh the queue: nothing changed, and the audit trail shows the replay was seen and ignored. |
| 1:25 | Open `/audit`. Every decision on one page: who, what, when, why, and the values before and after. That is the answer an auditor asks for, and the reason this beats a spreadsheet. |

## Notes for building the script

- The demo is run once per seed. `INV-1002`'s action changes state, so the replay beat uses the event for the *invoice document* (`evt-inv-1002`), which is idempotent regardless of the invoice's current status.
- `scripts/events/invoice-1002.json` must be byte-for-byte the body whose hash was stored for `evt-inv-1002` in the seed, otherwise the first post will return 409 instead of `duplicate`. Generate both from the same Go struct, or have the seed read this file.
- To rerun the demo from scratch: `docker compose run --rm app /seed`.
