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
for s in DATABASE_URL APP_DATABASE_URL R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY BACKUP_KEY SECRETS_KEY EMAIL_INGEST_SECRET SPLITWISE_MCP_URL_KAIRAV SPLITWISE_MCP_KEY_KAIRAV ANTHROPIC_API_KEY WORKERS_AI_TOKEN; do
  printf '%s' "<value>" | gcloud secrets create $s --data-file=-
done

gcloud iam service-accounts create money-run
gcloud iam service-accounts create money-scheduler
# let the service read its secrets
for s in DATABASE_URL APP_DATABASE_URL R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY BACKUP_KEY SECRETS_KEY EMAIL_INGEST_SECRET SPLITWISE_MCP_URL_KAIRAV SPLITWISE_MCP_KEY_KAIRAV ANTHROPIC_API_KEY WORKERS_AI_TOKEN; do
  gcloud secrets add-iam-policy-binding $s --member serviceAccount:money-run@$PROJECT.iam.gserviceaccount.com --role roles/secretmanager.secretAccessor
done

gcloud run deploy money-agent --source . --region $REGION \
  --service-account money-run@$PROJECT.iam.gserviceaccount.com \
  --min-instances 0 --max-instances 2 --memory 512Mi --timeout 900 --allow-unauthenticated \
  --set-secrets DATABASE_URL=DATABASE_URL:latest,APP_DATABASE_URL=APP_DATABASE_URL:latest,R2_ACCESS_KEY_ID=R2_ACCESS_KEY_ID:latest,R2_SECRET_ACCESS_KEY=R2_SECRET_ACCESS_KEY:latest,BACKUP_KEY=BACKUP_KEY:latest,SECRETS_KEY=SECRETS_KEY:latest,EMAIL_INGEST_SECRET=EMAIL_INGEST_SECRET:latest,SPLITWISE_MCP_URL_KAIRAV=SPLITWISE_MCP_URL_KAIRAV:latest,SPLITWISE_MCP_KEY_KAIRAV=SPLITWISE_MCP_KEY_KAIRAV:latest,ANTHROPIC_API_KEY=ANTHROPIC_API_KEY:latest,WORKERS_AI_TOKEN=WORKERS_AI_TOKEN:latest \
  --set-env-vars R2_ACCOUNT_ID=<id>,R2_BUCKET=money-agent,SCHEDULER_SA_EMAIL=money-scheduler@$PROJECT.iam.gserviceaccount.com,TICK_AUDIENCE=https://<service-url>/tick,DOCLING_URL=https://<docling-url>,WORKERS_AI_ACCOUNT_ID=<cloudflare-account-id>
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
SPLITWISE_MCP_URL_KAIRAV='<gateway url>' SPLITWISE_MCP_KEY_KAIRAV='<gateway key>' \
  moneyctl link-splitwise -member 1 -mcp-url-env SPLITWISE_MCP_URL_KAIRAV -mcp-key-env SPLITWISE_MCP_KEY_KAIRAV
```

(See *Splitwise* below for where the two values come from.)

Until the Android app lands (P1), the API can be driven with any client that signs requests (see
`backend/auth`), or with `moneyctl import-statement -member ID -account ID [-hint TEXT] FILE` for
statements: a PDF (a locked one is opened with passwords built from `-hint`, the email's description
of the password, and the household's stored details), or a CSV / `~|~` / fixed-width export or
.xlsx/.xls workbook. Store each member's details once:

```sh
moneyctl set-member-secrets -member 1 -name "LEGAL NAME" -dob YYYY-MM-DD -pan ABCDE1234F -mobile 98XXXXXXXX
```

They are sealed with `SECRETS_KEY` in `member_secret`, which only the owner role can read.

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

Splitwise's own API needs a Pro subscription, so the backend reaches Splitwise through a hosted MCP
gateway instead: the gateway holds an OAuth grant on your Splitwise account and the backend calls
three of its read tools over MCP (Streamable HTTP). The only new network destination is the gateway
URL you configure. Nothing is ever written to Splitwise; on the gateway, enable only the read tools.

### Composio (the supported gateway)

1. Create an account at https://composio.dev and open its dashboard (platform.composio.dev).
2. Connect the **Splitwise** toolkit: create an auth config for Splitwise with Composio-managed
   OAuth2, then connect an account and sign in to Splitwise as yourself when the OAuth window opens.
   Note the user id you connected it under (e.g. `kairav`).
3. Create an MCP server (MCP config) for Splitwise using that auth config. Allow at least these tools,
   and preferably only these:
   `SPLITWISE_GET_CURRENT_USER`, `SPLITWISE_GET_EXPENSES`, `SPLITWISE_GET_FRIENDS`.
4. Get the server's URL for your user id (the dashboard's connect / URL view, or the SDK's
   `composio.mcp.generate(user_id="kairav", mcp_config_id=<id>)`, reading `url`). Use the URL exactly
   as given; don't build it from the server id. Copy your project API key from the dashboard's
   settings; Composio expects it in the `x-api-key` header.
5. Store both as secrets and give the service access (skip this if you created them with the other
   secrets in section 3):

   ```sh
   printf '%s' '<mcp url>' | gcloud secrets create SPLITWISE_MCP_URL_KAIRAV --data-file=-
   printf '%s' '<api key>' | gcloud secrets create SPLITWISE_MCP_KEY_KAIRAV --data-file=-
   for s in SPLITWISE_MCP_URL_KAIRAV SPLITWISE_MCP_KEY_KAIRAV; do
     gcloud secrets add-iam-policy-binding $s --member serviceAccount:money-run@$PROJECT.iam.gserviceaccount.com --role roles/secretmanager.secretAccessor
   done
   ```

   Both are already in the `--set-secrets` line above
   (`SPLITWISE_MCP_URL_KAIRAV=SPLITWISE_MCP_URL_KAIRAV:latest,SPLITWISE_MCP_KEY_KAIRAV=SPLITWISE_MCP_KEY_KAIRAV:latest`);
   redeploy after creating them.
6. Link from your machine, with the same two values in the environment:

   ```sh
   SPLITWISE_MCP_URL_KAIRAV='<mcp url>' SPLITWISE_MCP_KEY_KAIRAV='<api key>' DATABASE_URL=... \
     go run ./cmd/moneyctl link-splitwise -member 1 \
       -mcp-url-env SPLITWISE_MCP_URL_KAIRAV -mcp-key-env SPLITWISE_MCP_KEY_KAIRAV
   ```

   It connects, checks the three tools are offered (and names any that are missing), reads your
   Splitwise user and prints it. Only the variable names are stored on the connection. If your key
   goes in `Authorization: Bearer` instead, add `-mcp-auth-header Authorization`.

If Composio ever renames a tool, set `SPLITWISE_MCP_TOOL_CURRENT_USER`, `SPLITWISE_MCP_TOOL_EXPENSES`
or `SPLITWISE_MCP_TOOL_FRIENDS` on the service to the new name; no code change is needed.

### Zapier MCP (not enough today)

Zapier's MCP offers only Splitwise "New Expense" (a trigger) and "Create Expense". It can't list
expenses updated since a date (so edits and deletions would be missed), the current user or friend
balances, so it can't run this sync. If Zapier adds those actions, point the same three
`SPLITWISE_MCP_TOOL_*` variables at them and link with `-mcp-auth-header Authorization` if its URL
needs a bearer key.

### Splitwise Pro (direct API)

With a Pro account you can skip the gateway: register an app at https://secure.splitwise.com/apps,
store its API key as a secret (e.g. `SPLITWISE_TOKEN_KAIRAV`, added to `--set-secrets`) and link with
`moneyctl link-splitwise -member 1 -token-env SPLITWISE_TOKEN_KAIRAV`.

## Home machine

Pull `backups/` and `books/` from R2 nightly (e.g. `rclone sync r2:money-agent ~/money-agent-backup`).
Restore: `moneyctl decrypt-backup -in X.dump.enc -out X.dump && pg_restore -d <db> X.dump`.
