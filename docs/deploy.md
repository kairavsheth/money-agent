# Deploying the backend (P0)

Everything runs on free tiers: Cloud Run (asia-south1), Neon Postgres, Cloudflare R2 and one Cloud
Scheduler job. You need accounts on Google Cloud (with a billing card, and a budget alert of about
₹100 a month), Neon and Cloudflare. No secret goes in the repository.

## 1. Neon

1. Create a project in the region closest to Mumbai (asia-south1), Postgres 16 or 17.
2. The default owner role (e.g. `neondb_owner`) runs migrations and the system jobs. Its pooled
   connection string becomes the `DATABASE_URL` secret.
3. Apply the schema once, from your machine:

   ```sh
   DATABASE_URL='postgres://neondb_owner:...@...neon.tech/neondb?sslmode=require' \
     go run ./cmd/moneyctl migrate
   ```

4. Create the login role that phone requests use. It must not be the owner, so row-level security
   applies to it:

   ```sql
   CREATE ROLE money_app_login LOGIN PASSWORD '<generate one>' IN ROLE money_app;
   ```

   Its connection string becomes the `APP_DATABASE_URL` secret.
5. Set an alert on compute-hour use at 70% of the monthly allowance. Nothing in the service polls
   the database or holds connections open, so the compute can sleep between requests.

## 2. Cloudflare R2

Create a bucket (e.g. `money-agent`; each night's books file and backup gets its own dated key) and an API token with Object Read & Write on that bucket only. You need the
account ID, access key ID and secret.

## 3. Secrets and service

```sh
PROJECT=<gcp-project>; REGION=asia-south1
gcloud services enable run.googleapis.com cloudscheduler.googleapis.com secretmanager.googleapis.com artifactregistry.googleapis.com

# One secret per value. BACKUP_KEY and SECRETS_KEY: openssl rand -base64 32 each (keep copies offline:
# backups can't be read without BACKUP_KEY, nor members' statement-password details without SECRETS_KEY).
# EMAIL_INGEST_SECRET: openssl rand -base64 32; the Email Worker signs with the same value (see Email intake)
for s in DATABASE_URL APP_DATABASE_URL R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY BACKUP_KEY SECRETS_KEY EMAIL_INGEST_SECRET COMPOSIO_API_KEY COMPOSIO_SPLITWISE_AUTH_CONFIG_ID ANTHROPIC_API_KEY WORKERS_AI_TOKEN; do
  printf '%s' "<value>" | gcloud secrets create $s --data-file=-
done

gcloud iam service-accounts create money-run
gcloud iam service-accounts create money-scheduler
# let the service read its secrets
for s in DATABASE_URL APP_DATABASE_URL R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY BACKUP_KEY SECRETS_KEY EMAIL_INGEST_SECRET COMPOSIO_API_KEY COMPOSIO_SPLITWISE_AUTH_CONFIG_ID ANTHROPIC_API_KEY WORKERS_AI_TOKEN; do
  gcloud secrets add-iam-policy-binding $s --member serviceAccount:money-run@$PROJECT.iam.gserviceaccount.com --role roles/secretmanager.secretAccessor
done

gcloud run deploy money-agent --source . --region $REGION \
  --service-account money-run@$PROJECT.iam.gserviceaccount.com \
  --min-instances 0 --max-instances 2 --memory 512Mi --timeout 900 --allow-unauthenticated \
  --set-secrets DATABASE_URL=DATABASE_URL:latest,APP_DATABASE_URL=APP_DATABASE_URL:latest,R2_ACCESS_KEY_ID=R2_ACCESS_KEY_ID:latest,R2_SECRET_ACCESS_KEY=R2_SECRET_ACCESS_KEY:latest,BACKUP_KEY=BACKUP_KEY:latest,SECRETS_KEY=SECRETS_KEY:latest,EMAIL_INGEST_SECRET=EMAIL_INGEST_SECRET:latest,COMPOSIO_API_KEY=COMPOSIO_API_KEY:latest,COMPOSIO_SPLITWISE_AUTH_CONFIG_ID=COMPOSIO_SPLITWISE_AUTH_CONFIG_ID:latest,ANTHROPIC_API_KEY=ANTHROPIC_API_KEY:latest,WORKERS_AI_TOKEN=WORKERS_AI_TOKEN:latest \
  --set-env-vars R2_ACCOUNT_ID=<id>,R2_BUCKET=money-agent,SCHEDULER_SA_EMAIL=money-scheduler@$PROJECT.iam.gserviceaccount.com,TICK_AUDIENCE=https://<service-url>/tick,DOCLING_URL=https://<docling-url>,WORKERS_AI_ACCOUNT_ID=<cloudflare-account-id>,PUBLIC_URL=https://<service-url>
```

`--allow-unauthenticated` is deliberate: Cloud Run's IAM can't check phone signatures, so the service
does it itself. Every route except `/healthz` and `/devices/register` (which needs a one-time code)
rejects unsigned requests, and `/tick` accepts only an OIDC token from the scheduler's service account
for the exact `TICK_AUDIENCE`. Deploy once to learn the URL, then set `TICK_AUDIENCE` and redeploy.

## 4. Scheduler

```sh
gcloud scheduler jobs create http money-tick --location $REGION --schedule '*/15 * * * *' \
  --uri https://<service-url>/tick --http-method POST \
  --oidc-service-account-email money-scheduler@$PROJECT.iam.gserviceaccount.com \
  --oidc-token-audience https://<service-url>/tick --attempt-deadline 600s
```

Jobs `/tick` runs: Splitwise poll every 15 minutes per linked member; assertion check and books check
nightly at 02:30 IST; encrypted `pg_dump` to R2 at 03:00 IST.

## 5. First use

```sh
moneyctl bootstrap -household "Sheth" -admin "Kairav"      # prints the admin's phone code
moneyctl link-splitwise -member 1 -composio               # prints a Splitwise consent link; open it
```

(See *Splitwise* below for the Composio setup. Other members link their own Splitwise from the app.)

Until the Android app lands (P1), the API can be driven with any client that signs requests (see
`backend/auth`), or with `moneyctl import-statement -member ID -account ID [-hint TEXT] FILE` for
statements: a PDF (a locked one is opened with passwords built from `-hint`, the email's description
of the password, and the household's stored details), or a CSV / `~|~` / fixed-width export or
.xlsx/.xls workbook. Store each member's details once:

```sh
moneyctl set-member-secrets -member 1 -name "LEGAL NAME" -dob YYYY-MM-DD -pan ABCDE1234F -mobile 98XXXXXXXX
```

They are sealed with `SECRETS_KEY` in `member_secret`, which only the owner role can read.

## Amazon Bedrock (optional AI provider)

Bedrock serves the same Claude Haiku 5.5 and Sonnet 5.5 the router uses, billed to an AWS account.
Each Claude model in `backend/router/models.yaml` has two routes, the Claude API first and Bedrock
second. Every call takes the first route that is configured, inside its budget and working, so
either provider alone is enough, and with both, Bedrock takes over when the Claude API errors, is
rate limited or reaches its cap. To prefer Bedrock, move its route first. The `bedrock` provider's
cap is `monthly_cap_usd` (USD 5 to start); a route can also have its own cap (see docs/router.md).

On the AWS side (console, signed in as an admin of the account):

1. **Region.** Use `ap-south-1` (Mumbai), the default; it is nearest the service. In Mumbai Claude 5.5
   is served only through *global* cross-Region inference profiles (`global.anthropic.claude-*`), which
   may run the request in any AWS Region. To keep requests in one geography, use a Region that has a
   geo profile (for example `us-east-1` with `us.anthropic.claude-*`, or `eu-central-1` with `eu.`),
   set `BEDROCK_REGION` to it and change the Bedrock route `endpoint`s in `models.yaml`; geo profiles
   cost about 10% more (set `price_in`/`price_out` on the route).
2. **Model access.** Open Amazon Bedrock → Model catalog, open Claude Haiku 5.5 and Claude Sonnet 5.5
   and submit Anthropic's one-time use-case form if the console asks for it. Anthropic models are
   billed through AWS Marketplace, so the account needs a valid payment method, and the first call
   subscribes the account to each model (the IAM policy below allows that).
3. **Credentials.** Pick one.
   - *IAM user with access keys (recommended).* IAM → Users → create `money-agent-bedrock` with no
     console access. Attach an inline policy:

     ```json
     {
       "Version": "2012-10-17",
       "Statement": [
         {"Effect": "Allow",
          "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"],
          "Resource": ["arn:aws:bedrock:*:*:inference-profile/global.anthropic.claude-*",
                       "arn:aws:bedrock:*::foundation-model/anthropic.claude-*",
                       "arn:aws:bedrock:::foundation-model/anthropic.claude-*"]},
         {"Effect": "Allow",
          "Action": ["aws-marketplace:ViewSubscriptions", "aws-marketplace:Subscribe"],
          "Resource": "*"}
       ]
     }
     ```

     A global profile is checked against three resources: the profile, the model in your Region,
     and the Region-less global model ARN (`arn:aws:bedrock:::...`); leaving any out denies the call.
     If an organization SCP denies Regions, it must allow `unspecified` for Bedrock.
     Then Security credentials → Create access key ("Application running outside AWS"). Keep the key
     ID and secret. Rotate them yearly.
   - *Bedrock API key.* Bedrock → API keys → Generate long-term API key, with an expiry. Simpler, but
     AWS suggests it for trying things out; the access-key route is easier to scope and audit.
4. **Spend.** In Billing → Budgets add a monthly cost budget with an email alert (the router's cap
   counts list prices; the budget catches anything else).

Store the credentials as secrets and give the service access:

```sh
# IAM access keys
printf '%s' '<access key id>' | gcloud secrets create BEDROCK_ACCESS_KEY_ID --data-file=-
printf '%s' '<secret access key>' | gcloud secrets create BEDROCK_SECRET_ACCESS_KEY --data-file=-
for s in BEDROCK_ACCESS_KEY_ID BEDROCK_SECRET_ACCESS_KEY; do
  gcloud secrets add-iam-policy-binding $s --member serviceAccount:money-run@$PROJECT.iam.gserviceaccount.com --role roles/secretmanager.secretAccessor
done
gcloud run services update money-agent --region $REGION \
  --update-secrets BEDROCK_ACCESS_KEY_ID=BEDROCK_ACCESS_KEY_ID:latest,BEDROCK_SECRET_ACCESS_KEY=BEDROCK_SECRET_ACCESS_KEY:latest \
  --update-env-vars BEDROCK_REGION=ap-south-1
# or, with a Bedrock API key instead: a BEDROCK_API_KEY secret, mapped the same way
```

| Variable | Meaning |
| --- | --- |
| `BEDROCK_ACCESS_KEY_ID`, `BEDROCK_SECRET_ACCESS_KEY` | IAM access keys; requests are signed with SigV4 |
| `BEDROCK_SESSION_TOKEN` | Only for temporary credentials |
| `BEDROCK_API_KEY` | Bedrock API key; used instead of the access keys when set |
| `BEDROCK_REGION` | Default `ap-south-1` |

The variables are `BEDROCK_`-prefixed on purpose, so they never mix with the R2 keys. Without them the
Bedrock routes are skipped like any unconfigured provider. The first call with a new output schema
can take up to about 90 seconds while Bedrock compiles it (cached for 24 hours after); a call that
times out meanwhile falls through to the next route or model as usual.

## Email intake

Bank mail reaches the backend through a Cloudflare Email Worker (`email-worker/`, deploy steps in
[email-worker/README.md](../email-worker/README.md)):

1. Each member's Gmail forwards bank mail (statements and alerts) to their own address on the owner's
   domain, e.g. `kairav@money.<domain>`. Register each address for its member:
   `moneyctl add-email-route -member <id> -address kairav@money.<domain>`. Mail to an unregistered
   address is rejected by the Worker.
2. The Worker signs each raw message with `EMAIL_INGEST_SECRET` and posts it to `/ingest/email`. If
   the backend can't be reached it parks the mail in R2 under `mail/pending/`; `/tick` takes it from there.
3. The backend keeps the raw message in R2 (`mail/raw/<sha256>.eml`, never expire this prefix) and one
   `raw_event` (source `email`) with the redacted text. Statement attachments (password-protected PDFs,
   or CSV/Excel) are unlocked with passwords built from the email's hint and the household's stored
   details (`moneyctl set-member-secrets`), matched to the registry account by the last four digits
   printed on the statement (or the sender domain, when an account's `sender_ids` lists it), and imported.
4. A statement that can't be opened or matched opens an inbox item (`statement_locked`,
   `statement_unmatched`, `statement_unreadable`). The member answers with
   `POST /email/attachments/{id}/import` and `{"account_id": ..., "password": ...}`. Locked statements
   are also retried by `/tick` once someone in the household saves their details.

PDFs whose text layer doesn't add up wait for `/tick`, which sends them to docling, so the Worker's
request stays short.

## Docling (PDF fallback)

A separate Cloud Run service built from `docling/`, used only when a PDF's text layer doesn't parse
or doesn't add up. The image carries every model, so it never downloads anything at runtime. It
needs memory for the models and isn't public: only the backend's service account may call it.

```sh
gcloud run deploy docling --source docling --region $REGION \
  --no-allow-unauthenticated --min-instances 0 --max-instances 1 \
  --memory 4Gi --cpu 2 --timeout 600 --concurrency 2
gcloud run services add-iam-policy-binding docling --region $REGION \
  --member serviceAccount:money-run@$PROJECT.iam.gserviceaccount.com --role roles/run.invoker
```

Set the backend's `DOCLING_URL` to the docling service URL (requests carry an ID token for it).

## Splitwise

Splitwise's own API needs a Pro subscription, so every member links their own Splitwise through
**Composio's managed OAuth**: the owner sets up one Composio project for the deployment, and each
member signs in to Splitwise once from the app (or with `moneyctl`). Composio holds each member's
OAuth grant; the backend stores only the member's Composio user id (`money-<household>-<member>`) and
connected-account id, never a token, and calls three read tools through Composio's REST API
(`https://backend.composio.dev`, the approved destination). Nothing is ever written to Splitwise.

### Owner: one-time setup

1. Create an account at https://composio.dev and open the dashboard (platform.composio.dev).
2. Create an **auth config** for the **Splitwise** toolkit with **Composio-managed OAuth** (OAuth2,
   Composio's own Splitwise app; no Splitwise developer app needed). Copy its id (`ac_...`).
3. Copy the project's **API key** from the dashboard's settings.
4. Store both as secrets and give the service access (skip if you created them with the other secrets
   in section 3):

   ```sh
   printf '%s' '<project api key>' | gcloud secrets create COMPOSIO_API_KEY --data-file=-
   printf '%s' '<ac_...>' | gcloud secrets create COMPOSIO_SPLITWISE_AUTH_CONFIG_ID --data-file=-
   for s in COMPOSIO_API_KEY COMPOSIO_SPLITWISE_AUTH_CONFIG_ID; do
     gcloud secrets add-iam-policy-binding $s --member serviceAccount:money-run@$PROJECT.iam.gserviceaccount.com --role roles/secretmanager.secretAccessor
   done
   ```

   Both are in the `--set-secrets` line above. Set `PUBLIC_URL=https://<service-url>` too (in
   `--set-env-vars` above): after consent Composio sends the browser to `PUBLIC_URL/splitwise/linked`,
   which finishes the link at once. Without it Composio shows its own page and the link finishes on
   the app's next status check or the next `/tick`. Redeploy.

Optional: `COMPOSIO_SPLITWISE_TOOLKIT_VERSION` pins the Splitwise toolkit version sent with tool calls
(default: Composio's latest; set it if Composio starts refusing unversioned calls).
`SPLITWISE_MCP_TOOL_CURRENT_USER`, `SPLITWISE_MCP_TOOL_EXPENSES` and `SPLITWISE_MCP_TOOL_FRIENDS`
rename the three tools if Composio ever does (defaults `SPLITWISE_GET_CURRENT_USER`,
`SPLITWISE_GET_EXPENSES`, `SPLITWISE_GET_FRIENDS`); no code change is needed.

### Each member: link their Splitwise

- **From the app**: People → *Link Splitwise*. The browser opens Composio's consent page (it shows
  Composio's branding, since the OAuth app is Composio's), the member signs in to Splitwise as
  themselves and allows access; back in the app the row shows their Splitwise name. *Unlink* stops
  syncing. API: `POST/GET/DELETE /splitwise/link` (docs/api.md).
- **From your machine** (`COMPOSIO_API_KEY`, `COMPOSIO_SPLITWISE_AUTH_CONFIG_ID` and `DATABASE_URL`
  in the environment):

  ```sh
  go run ./cmd/moneyctl link-splitwise -member 2 -composio     # prints the link, waits, prints the Splitwise user
  go run ./cmd/moneyctl unlink-splitwise -member 2
  ```

  Send the printed link to that member; they open it and sign in as themselves.

The 15-minute `/tick` syncs every active link. If a member's grant stops working (Composio reports the
account expired or failed), their sync stops and they get one inbox item (*Splitwise stopped syncing:
link your Splitwise again*); linking again resumes from where sync left off. Re-linking keeps the old
account syncing until the new one is allowed, then deletes it at Composio. A member can only re-link
the same Splitwise user they synced before (another account would mix two people's expenses).
Unlinking deletes the account at Composio; everything already synced stays in the ledger.

### Splitwise Pro (direct API)

With a Pro account you can skip Composio: register an app at https://secure.splitwise.com/apps,
store its API key as a secret (e.g. `SPLITWISE_TOKEN_KAIRAV`, added to `--set-secrets`) and link with
`moneyctl link-splitwise -member 1 -token-env SPLITWISE_TOKEN_KAIRAV`.

*Legacy:* connections linked earlier with a hand-made MCP gateway URL + key
(`link-splitwise -mcp-url-env VAR -mcp-key-env VAR`, secrets `SPLITWISE_MCP_URL_<NAME>` /
`SPLITWISE_MCP_KEY_<NAME>`) keep working; link those members through Composio and drop the secrets.

## Home machine

Pull `backups/` and `books/` from R2 nightly (e.g. `rclone sync r2:money-agent ~/money-agent-backup`).
Restore: `moneyctl decrypt-backup -in X.dump.enc -out X.dump && pg_restore -d <db> X.dump`.
