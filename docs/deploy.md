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
for s in DATABASE_URL APP_DATABASE_URL R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY BACKUP_KEY SECRETS_KEY EMAIL_INGEST_SECRET SPLITWISE_TOKEN_KAIRAV ANTHROPIC_API_KEY WORKERS_AI_TOKEN; do
  printf '%s' "<value>" | gcloud secrets create $s --data-file=-
done

gcloud iam service-accounts create money-run
gcloud iam service-accounts create money-scheduler
# let the service read its secrets
for s in DATABASE_URL APP_DATABASE_URL R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY BACKUP_KEY SECRETS_KEY EMAIL_INGEST_SECRET SPLITWISE_TOKEN_KAIRAV ANTHROPIC_API_KEY WORKERS_AI_TOKEN; do
  gcloud secrets add-iam-policy-binding $s --member serviceAccount:money-run@$PROJECT.iam.gserviceaccount.com --role roles/secretmanager.secretAccessor
done

gcloud run deploy money-agent --source . --region $REGION \
  --service-account money-run@$PROJECT.iam.gserviceaccount.com \
  --min-instances 0 --max-instances 2 --memory 512Mi --timeout 900 --allow-unauthenticated \
  --set-secrets DATABASE_URL=DATABASE_URL:latest,APP_DATABASE_URL=APP_DATABASE_URL:latest,R2_ACCESS_KEY_ID=R2_ACCESS_KEY_ID:latest,R2_SECRET_ACCESS_KEY=R2_SECRET_ACCESS_KEY:latest,BACKUP_KEY=BACKUP_KEY:latest,SECRETS_KEY=SECRETS_KEY:latest,EMAIL_INGEST_SECRET=EMAIL_INGEST_SECRET:latest,SPLITWISE_TOKEN_KAIRAV=SPLITWISE_TOKEN_KAIRAV:latest,ANTHROPIC_API_KEY=ANTHROPIC_API_KEY:latest,WORKERS_AI_TOKEN=WORKERS_AI_TOKEN:latest \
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
moneyctl link-splitwise -member 1 -token-env SPLITWISE_TOKEN_KAIRAV
```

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

The Splitwise key: register an app at https://secure.splitwise.com/apps and copy its API key. It
reads everything your Splitwise account can see; P0 never writes to Splitwise.

## Home machine

Pull `backups/` and `books/` from R2 nightly (e.g. `rclone sync r2:money-agent ~/money-agent-backup`).
Restore: `moneyctl decrypt-backup -in X.dump.enc -out X.dump && pg_restore -d <db> X.dump`.
