# Billsplit

A bill-splitting web app that works on phones. Upload a photo of a receipt, and while a vision LLM
(Qwen3.5-397B-A17B on DeepInfra, through the same pipeline as `../receiptdemo`) reads it, type in who's at the table.
Then drag items onto people (long-press on touch screens), or tap items and then tap a person.

It's one Go binary. The UI is plain HTML/CSS/JS in `web/`, embedded at build time, with no npm or build step.

## Run

```sh
go build -o billsplit .
./billsplit -addr :8080            # API key from $DEEPINFRA_API_KEY, or the ./key file
./billsplit -mock testdata/mock_restaurant.json   # UI demo / dev, no model calls
go test ./...                                      # unit + HTTP tests
python -I e2e/e2e.py http://127.0.0.1:8080/        # browser test, against a -mock server (needs Playwright)
```

## How splitting works

- **Items** (products, deposits, cover charges) are split equally between everyone they're assigned to.
  Drop an item on a second person to share it. Use **Split ×N** to break "3 × beer" into separate items.
- **Discounts or deposits tied to one product** (`applies_to_index`) are folded into that product.
- **Bill-level charges** (service charge, tip, tax, fees, rounding, bill-wide discounts, and any gap between
  the item sum and the printed total) are spread in proportion to what each person had.
  Charges can also be dragged onto one or more people (e.g. a tip only two people pay); then they're split only
  between those people. Select a charge and tap Edit to pick who pays it and to switch to "equally".
- **Shared-item prompt:** the model flags lines a table usually shares (`likely_shared`: large water or wine
  bottles, bread, coperto, platters). A multilingual keyword check backs it up in the browser. Once there
  are at least 2 people, the app offers to split these evenly between everyone. "Everyone" items
  automatically include people added later.
- Totals are rounded to the currency's minor unit with largest-remainder rounding, so they always add up to the bill.
- State lives in `localStorage`, so a page reload keeps the split. Names are kept for the next bill.

## Rate limiting

There's a limit of **5 bills per hour per IP** (`-rate-limit 5 -rate-window 1h`, `-rate-limit 0` turns it off).
It's a sliding window kept in memory, so it resets when the server restarts.

- The IP comes **only** from `X-Forwarded-For`. Requests without that header (for example direct access,
  not through the proxy) are **not** limited.
- For a chain like `client, proxy1`, the **rightmost** address is used, because the client can forge the
  entries on the left. This assumes exactly one trusted reverse proxy in front, which appends the address it
  saw. Behind two proxies, the rightmost entry would be the first proxy's address.
- Only accepted uploads count. Bad uploads (not an image, too large) give the slot back.
- Over the limit, the API returns `429` with `Retry-After`, and the UI shows when to try again.
- The IP and the full header are logged on every `/api` request (`ip`, `xff`), on `job started`, and on
  `rate limited` warnings.

## API

- `POST /api/receipts` (multipart field `image`) → `202 {id, status: "processing"}`
- `GET /api/receipts/{id}` → `{status: processing|done|error, result}`. Jobs are kept in memory for 6 h.

## Extraction reliability

- **Small photos are enlarged** on the server to 1600 px on the long side before they go to the model
  (`upscale.go`). The model reads images in 28 px patches, so a 338×450 chat-app thumbnail gave it only about
  200 image tokens. It came back with the total and no items, or with wrong prices.
- **The model answers in a compact line format, not JSON** (`lineformat.go`). In JSON-schema mode it often
  returned an empty item list for long receipts. Line rows are reliable and about 4× shorter, so extraction is
  faster and cheaper. The server converts them into the same JSON the API always returned.
- **First attempt is a double request** (`-hedge 2`): two identical requests run in parallel and the first
  one that passes validation wins. This covers the model occasionally returning an empty item list, and
  slow responses from the API. It costs about $0.002 more per receipt. `-hedge 1` turns it off.
- Per-request timeout is 240 s and the whole job gets 10 min. The API sometimes takes over 100 s.
- If no items come back at all, the UI says so and offers to retry, take a new photo, or enter items by hand.

## Changes from receiptdemo

- `extract.go` is the demo's pipeline (prompt, arithmetic validation, one retry with feedback), with the CLI
  parts removed.
- The model now answers in a line format instead of strict-schema JSON (see above). The API's receipt JSON
  (`receipt_schema.json`) is unchanged apart from the new `items[].likely_shared`.

## License

[WTFPL](LICENSE): do what you want with it.
