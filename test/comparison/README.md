# Access-check comparison test

`comparison_test.go` sends the same requests to the live
`lfx.access_check.request` and `lfx.access_check.read_tuples` subjects and to
the indexer's handlers in process, then reports how many answers matched, by
category. Run it in dev while the live service is the only subscriber, before
the indexer joins the queue group. Never run it against prod.

The in-process side uses no cache, so it compares parsing, validation,
batching and OpenFGA answers. Cache behavior is covered by the unit and
integration tests.

## Input

A JSON Lines file, one request per line. Keep it outside the repository: real
requests contain usernames. The test prints categories and counts only.

```json
{"category": "granted", "subject": "check", "payload": "project:example#viewer@user:example"}
{"category": "batch", "subject": "check", "payload": "project:example#viewer@user:example\nproject:example#writer@user:example"}
{"category": "invalid line", "subject": "check", "payload": "not-a-check"}
{"category": "read", "subject": "read_tuples", "payload": "{\"user\":\"user:example\",\"object_type\":\"project\"}"}
```

`subject` is `check` or `read_tuples`. `category` is free text; cover at least
granted, denied, inherited, team, wildcard, unknown object, invalid line and
read tuples.

## Run

1. Port-forward dev NATS to a local port other than 4222, and dev OpenFGA.
2. Set the store and model the live service uses: `OPENFGA_STORE_ID` (or
   `OPENFGA_STORE_NAME`) and `OPENFGA_AUTH_MODEL_ID`.
3. Run:

   ```bash
   NATS_URL=nats://127.0.0.1:<nats-port> \
   OPENFGA_API_URL=http://127.0.0.1:<openfga-port> \
   OPENFGA_STORE_ID=<store> OPENFGA_AUTH_MODEL_ID=<model> \
   COMPARISON_INPUT=<path> \
   go test -tags devcomparison -v ./test/comparison/...
   ```

4. Expect `mismatch=0` in every category. Stop the port-forwards.

Without `COMPARISON_INPUT` the comparison is skipped; `TestCompareFunctions`
still checks the comparison rules.
