# Email worker

A Cloudflare Email Worker. Gmail filters forward bank emails (password-protected statement PDFs and
transaction alerts) to addresses on your domain. Cloudflare Email Routing hands each message to this
Worker, which signs it and posts the raw MIME to the backend (`/ingest/email`). There is no build step
and no npm dependency.

## Deploy

1. Add your domain to Cloudflare (DNS must be on Cloudflare) and enable **Email Routing** for it
   (Email > Email Routing; accept the MX/SPF records it offers).
2. Create the R2 bucket `money-agent` (the backend's bucket; see docs/deploy.md). Lifecycle note:
   `mail/pending/` is a queue the backend drains, so it needs no long expiry (an optional rule
   at 30 days catches anything stuck). `mail/raw/` is the backend's permanent archive: never add
   an expiry rule there.
3. Make the shared secret: `openssl rand -base64 32`.
4. In this directory, store it on the Worker:
   `npx wrangler@4.45.0 secret put EMAIL_INGEST_SECRET`
5. Store the same value on Cloud Run as `EMAIL_INGEST_SECRET` via Secret Manager (create the secret,
   grant the `money-run` service account accessor, add it to the service's secrets).
6. Set `INGEST_URL` in `wrangler.toml` to your Cloud Run URL plus `/ingest/email`, then
   `npx wrangler@4.45.0 deploy`.
7. In Cloudflare Email Routing, route each member's address (e.g. `kairav@money.<domain>`) or a
   catch-all to the `money-email-worker` Worker (Routing rules > Send to a Worker).
8. Register each address on the backend:
   `moneyctl add-email-route --member <id> --address kairav@money.<domain>`
   Until registered, the backend answers 422 and the mail is rejected.
9. In each member's Gmail: Settings > Forwarding and POP/IMAP > Add a forwarding address. Gmail sends a
   confirmation code mail to that address. It reaches the backend as an ordinary email, and reading the
   code through `moneyctl` is not built yet. For now, temporarily route the address to a real inbox in
   Email Routing, confirm in Gmail, then switch the route back to the Worker.
10. Create Gmail filters, e.g. `from:(hdfcbank.net OR icicibank.com ...) (has:attachment OR
    subject:(alert|transaction|statement))` with action **Forward to** the address.

## Request contract

`POST INGEST_URL`, body is the raw MIME (at most 25 MiB; larger mail is rejected at the door).

| Header | Value |
| --- | --- |
| `Content-Type` | `message/rfc822` |
| `X-Email-Timestamp` | Unix seconds, decimal |
| `X-Envelope-From` / `X-Envelope-To` | SMTP envelope addresses, lowercased |
| `X-Content-SHA256` | hex SHA-256 of the body |
| `X-Email-Signature` | hex `HMAC-SHA256(key = EMAIL_INGEST_SECRET as UTF-8, data = ts + "\n" + from + "\n" + to + "\n" + sha)` |

Test vector: secret `test-secret`, ts `1764720000`, from `a@b.c`, to `kairav@mail.example.in`, body
`hello` gives sha `2cf24dba...9824` and signature `1ebd942a3588c8be33adb3737d5ad9cb42f21dd5487488c6340c84ab667fc8c2`.

| Response | Worker does |
| --- | --- |
| 2xx | Done. |
| 422 | Unknown recipient address: bounce with "Unknown recipient". Nothing stored. |
| anything else (other 4xx including 401, 5xx), network error, timeout (default 60 s, `INGEST_TIMEOUT_MS`) | Park the raw mail at `mail/pending/<ts>-<sha>.eml` in R2 with metadata `envelope_from`, `envelope_to`, `received_at`. The backend's `/tick` drains it. |

If the R2 write itself fails, the Worker throws and Cloudflare treats delivery as failed. If the
secret or `INGEST_URL` is missing, mail is parked too. The Worker logs only status, error name and the
sha, never addresses, subjects or content.

## Tests

`node --test` (Node 22+). No install needed.
