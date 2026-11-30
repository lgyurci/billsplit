# Billsplit

Bill-splitting web app that works on phones. The user uploads a receipt photo, a vision LLM extracts the line items
in the background, and the user drags items onto people. The whole app is one Go binary with the UI embedded.
README.md is the user-facing doc (how splitting works, rate limits, API). This file is for working on the code.

## Layout

| File | What's in it |
|---|---|
| `server.go` | `main()` and flags, HTTP routes, in-memory job store (6 h TTL), `-mock` mode |
| `extract.go` | LLM pipeline: request, `validate()` arithmetic, one retry with feedback, the parallel first attempt (`raceModel`). Ported from `../receiptdemo/main.go` |
| `lineformat.go` | Parses the model's **line-format** answer (`ITEMS` rows + `META` JSON line) into the `Receipt` struct. See the next section for why it isn't JSON |
| `upscale.go` | Enlarges images under 1600 px on the long side (stdlib bilinear) before sending them to the model |
| `ratelimit.go` | `X-Forwarded-For` parsing (rightmost entry) and a sliding-window limiter |
| `receipt_system_prompt.md` | Embedded with `//go:embed`. Extraction rules plus the **Output format** section that defines the line format |
| `receipt_schema.json` | Documents the `Receipt` JSON the **API returns** to the browser. It is **not** sent to the model anymore |
| `web/` | `index.html`, `app.css`, `app.js`: vanilla JS, no build step, embedded with `//go:embed web` |
| `testdata/` | `sample_receipt.jpg` (real invoice), `mock_restaurant.json` (made-up 6-person bill, total 42785 HUF) |
| `e2e/e2e.py` | Playwright browser test that runs against mock mode |
| `key` | DeepInfra API key. **Gitignored; never commit it or print it.** `$DEEPINFRA_API_KEY` takes precedence |

## Commands

```sh
go vet ./... && go test ./...          # unit + HTTP tests, no network, run these after every change
go build -o billsplit .                # REBUILD after any change in web/, the prompt or the schema: they're embedded
./billsplit -addr :8080                # real model
./billsplit -addr 127.0.0.1:8091 -mock testdata/mock_restaurant.json -mock-delay 4s   # free, for UI work
python -I e2e/e2e.py http://127.0.0.1:8091/    # browser test (needs the mock server above). Screenshots go to e2e/shots/
```

- **Restarting the server:** don't use `pkill -f billsplit...`, because the pattern matches the shell running the
  command and kills it (exit 144). Kill by PID instead:
  `for p in $(pgrep -x billsplit); do kill $p; done`. Start it detached:
  `setsid nohup ./billsplit -addr :8080 >> billsplit.log 2>&1 &`.
- Logs are JSON lines in `billsplit.log`. Useful `msg` values: `job started`, `attempt done` (with `issues` and
  `elapsed_ms`), `job finished` (with `cost_usd`), `rate limited`, `upscaled small image`.
- **Real API calls cost money** (about $0.004–0.006 per receipt on the old Qwen3-VL; Qwen3.5-397B is ~2–3× pricier per token, not yet measured) and are slow: 30–110 s per call, sometimes worse.
  Use mock mode for UI work. When testing extraction, hit the real API on purpose and check the log.
- **Development environment (throwaway VM):** Go is installed in `/usr/local/go`, and Playwright with Chromium in
  the venv `/opt/pw` (`/opt/pw/bin/python`). If the VM was rebuilt, reinstall them.

## Gotchas / invariants

- **The model answers in a line format, not JSON.** With a strict JSON schema, and also with `json_object` mode,
  Qwen3-VL on DeepInfra often returned `"items": []` for long receipts (40-line Lidl receipt: 4 of 5 runs, even
  from a perfect text transcript). It still filled in the total, and its warnings claimed every line was legible.
  Putting `items` first in the schema or strengthening the prompt didn't help. Plain `kind | name | … | shared`
  rows never came back empty and use about 4× fewer output tokens.
  - Don't go back to `response_format` JSON without re-testing on `testdata/` plus a long supermarket receipt.
  - **A two-pass approach (transcribe, then structure) was tested and rejected:** about 50 s slower, and not
    clearly more accurate.
- **Adding an item field touches 5 places, and they must stay in sync:**
  1. The column list in the prompt's **Output format** section.
  2. `itemColumns` and `parseItem()` in `lineformat.go`.
  3. The `Item` struct.
  4. `receipt_schema.json` (API documentation).
  5. `importReceipt()` in `web/app.js`.

  Also update the answers in the tests and `testdata/mock_restaurant.json` (the mock is in API JSON format, not the line format).
- **`likely_shared`** (per item) drives the "split these evenly?" prompt. The model sets it, and `looksShared()` in
  `app.js` ORs in a keyword check. That regex must match whole words only, using Unicode lookarounds with the
  `u` flag; `\b` breaks on accented letters. An earlier bug matched "tál" inside "gyros**tál**".
- **Money model, all in `app.js`:**
  - *Assignable items* are `product`, `deposit` and `cover_charge`. Each is split equally between its sharers.
  - *Adjustments:* lines with `applies_to_index` (product discounts, deposits) are folded into their parent item.
  - *Extras:* everything else, plus a synthetic `difference` line when the items don't add up to the printed
    total. Extras are spread in proportion to each person's subtotal, or equally if the user picks that. By default
    that's over the whole table (`assignees: []`), and nothing is spread until some item is assigned. Extras can be
    dragged or tapped onto people like items; then `assignees` limits the split to those people. If the chosen
    people have no items yet, the proportional split falls back to equal. Extras never use `everyone: true`: the
    "Everyone" action resets them to the whole table.
  - *Rounding:* per-person totals use largest-remainder rounding to the currency's minor unit
    (`ZERO_DEC` currencies have none), so they always add up to the bill. The e2e test checks the sum is exactly 42785.
- **"Everyone" items** use `item.everyone = true`, not a list of people, so people added later are included automatically.
- **Extraction reliability (each fix came from a real failure, so keep them):**
  - Small images get upscaled. A 338×450 thumbnail came back with the total and no items.
  - The first attempt sends `-hedge 2` identical requests in parallel and takes the first one that passes
    validation. The model sometimes returns `items: []`.
  - `validate()` flags empty items so the retry feedback addresses it.
  - The model is `Qwen/Qwen3.5-397B-A17B`, a thinking model. `-reasoning-effort none` (default; `$REASONING_EFFORT` overrides the
    default, the flag overrides both) turns thinking off:
    reasoning tokens would count against `-max-tokens` and add latency.
  - The per-request timeout is 240 s. 120 s was killing slow but valid calls.
  - `validate()` allows a negative `product` only together with a negative quantity: that's a cancelled
    (storno) line. Otherwise the retry feedback would push the model to make cancellations positive.
  - **Hungarian receipt notes in the prompt:** the quantity line is printed *above* its item, repeated lines
    are separate purchases, `KEDVEZMÉNY` is a discount, `VISSZAV.DÍJ` is a deposit.
  - **Known hard case:** crumpled receipts where the price column looks shifted against the names. Expect small
    errors there; the UI shows a "Difference to printed total" line and the user can edit items.
- **Rate limit:** 5 bills per hour per IP, counting accepted uploads only. The IP comes **only** from the rightmost
  `X-Forwarded-For` entry. Requests without the header are exempt, by design (the user asked for this). The slot is
  reserved before the body is read and released on invalid uploads.
- **UI state** lives in `localStorage` (`billsplit:v1`). If you change its shape, bump the version or migrate old
  data in `load()`. The photo itself is session-only (object URL).
- **Touch drag:** long-press 260 ms to start; `touch-action: pan-y` on items, plus a non-passive `touchmove`
  `preventDefault` while dragging. Taps go through the `click` listener; `suppressClickUntil` swallows the click
  that ends a drag. Test any change here with the touch section of `e2e/e2e.py`, not just mouse drags.
- `app.js` re-renders the whole `#app` with `innerHTML` on every change. Escape all text with `esc()`: item names
  come from the model, and people's names are typed in by users.
- **File ownership:** files in `/srv` are shared with the host (uid 1000). After creating files as root, run
  `chown -R 1000:1000 /srv/billsplit`.
