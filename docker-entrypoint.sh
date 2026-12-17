#!/bin/sh
set -e
# /seed waits for Postgres, applies the schema if the supplier table is missing,
# and loads the demo data only when there is none, so restarts keep your state.
/seed --if-empty
# With no arguments run the server. `docker compose run --rm app /seed` runs a
# full reseed instead (after the no-op above).
if [ $# -eq 0 ]; then
  set -- /server
fi
exec "$@"
