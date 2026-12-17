# Deploying

Everything runs on free tiers: Cloud Run (asia-southeast1, Singapore), Neon Postgres, Cloudflare R2 and one Cloud
Scheduler job. You need accounts on Google Cloud (with a billing card, and a budget alert of about
₹100 a month), Neon and Cloudflare. No secret goes in the repository.

## 1. Neon

1. Create a project in AWS Singapore (aws-ap-southeast-1), next to Cloud Run.
2. The default owner role (e.g. `neondb_owner`) runs migrations and the system jobs. Its **direct**
   (non-pooled) connection string becomes the `DATABASE_URL` secret: migrations hold a session
   advisory lock, which PgBouncer's transaction pooling can't keep on one server connection.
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

   Its pooled connection string (host with `-pooler`) becomes the `APP_DATABASE_URL` secret. Member
   requests set their RLS settings with `set_config(..., true)` inside a transaction, which is safe
   under transaction pooling.
5. Set an alert on compute-hour use at 70% of the monthly allowance. Nothing in the service polls
   the database or holds connections open, so the compute can sleep between requests.

## 2. Cloudflare R2

Create a bucket (e.g. `money-agent`; each night's books file and backup gets its own dated key) and an API token with Object Read & Write on that bucket only. You need the
account ID, access key ID and secret.

## 3. Google Cloud: secrets, services and continuous deployment

Both Cloud Run services deploy themselves from GitHub Actions on every push to `main`:

| Service | Workflow | Runs when | What it does |
| --- | --- | --- | --- |
| `money-agent` (backend) | `ci.yml`, job `deploy-backend` | the Go tests pass and something that goes into the image changed (`backend/`, `cmd/`, `migrations/`, `schema.sql`, `go.mod`, `Dockerfile`, ...) | builds the root `Dockerfile`, pushes it to Artifact Registry, deploys it, checks `/health` |
| `docling` | `docling.yml` | `docling/` changed | builds the image, proves it converts a PDF with networking off, pushes that same image, deploys it |

Either can be re-run by hand from the Actions tab (*Run workflow* on `main`). A deploy changes only
the image: memory, CPU, scaling, the service account, env vars and secrets are set once with the
commands below and every deploy keeps them. To change a setting later, use
`gcloud run services update` (it survives later deploys).

GitHub authenticates to Google with **Workload Identity Federation**: GitHub's OIDC token for a run
on `main` of this repository is exchanged for a short-lived token of a deploy service account. There
is no JSON key to store or rotate.

### 3a. Project, APIs, image repository

```sh
PROJECT=<gcp-project>; REGION=asia-southeast1; REPO=kairavsheth/money-agent
PROJECT_NUMBER=$(gcloud projects describe $PROJECT --format 'value(projectNumber)')
gcloud config set project $PROJECT

gcloud services enable run.googleapis.com cloudscheduler.googleapis.com secretmanager.googleapis.com \
  artifactregistry.googleapis.com iam.googleapis.com iamcredentials.googleapis.com sts.googleapis.com

gcloud artifacts repositories create money-agent --repository-format docker --location $REGION
# keep the last 3 images of each service (the docling image is several GB; storage is billed)
cat > /tmp/cleanup.json <<'JSON'
[{"name": "keep-recent", "action": {"type": "Keep"}, "mostRecentVersions": {"keepCount": 3}},
 {"name": "delete-old", "action": {"type": "Delete"}, "condition": {"olderThan": "7d"}}]
JSON
gcloud artifacts repositories set-cleanup-policies money-agent --location $REGION --policy /tmp/cleanup.json
```

### 3b. Service accounts

```sh
gcloud iam service-accounts create money-run          # the backend runs as this
gcloud iam service-accounts create money-scheduler    # Cloud Scheduler calls /tick as this
gcloud iam service-accounts create docling-run        # docling runs as this (needs no roles)
gcloud iam service-accounts create github-deploy      # GitHub Actions deploys as this

RUN_SA=money-run@$PROJECT.iam.gserviceaccount.com
DOCLING_SA=docling-run@$PROJECT.iam.gserviceaccount.com
DEPLOY_SA=github-deploy@$PROJECT.iam.gserviceaccount.com

# the deployer may push images, update Cloud Run services, and start them as their runtime accounts
gcloud artifacts repositories add-iam-policy-binding money-agent --location $REGION \
  --member serviceAccount:$DEPLOY_SA --role roles/artifactregistry.writer
gcloud projects add-iam-policy-binding $PROJECT --member serviceAccount:$DEPLOY_SA --role roles/run.developer
for sa in $RUN_SA $DOCLING_SA; do
  gcloud iam service-accounts add-iam-policy-binding $sa \
    --member serviceAccount:$DEPLOY_SA --role roles/iam.serviceAccountUser
done
```

### 3c. Workload Identity Federation for GitHub

```sh
gcloud iam workload-identity-pools create github --location global --display-name "GitHub Actions"
# only runs of this repository on main may sign in
gcloud iam workload-identity-pools providers create-oidc github --location global \
  --workload-identity-pool github --display-name "GitHub" \
  --issuer-uri https://token.actions.githubusercontent.com \
  --attribute-mapping 'google.subject=assertion.sub,attribute.repository=assertion.repository,attribute.ref=assertion.ref' \
  --attribute-condition "assertion.repository == '$REPO' && assertion.ref == 'refs/heads/main'"
gcloud iam service-accounts add-iam-policy-binding $DEPLOY_SA --role roles/iam.workloadIdentityUser \
  --member "principalSet://iam.googleapis.com/projects/$PROJECT_NUMBER/locations/global/workloadIdentityPools/github/attribute.repository/$REPO"

echo "GCP_WIF_PROVIDER=projects/$PROJECT_NUMBER/locations/global/workloadIdentityPools/github/providers/github"
echo "GCP_DEPLOY_SA=$DEPLOY_SA"
```

Then in GitHub: repository → Settings → Secrets and variables → Actions → **Variables** tab (none of
these are secret), add:

| Variable | Value |
| --- | --- |
| `GCP_PROJECT_ID` | the project id |
| `GCP_WIF_PROVIDER` | printed above: `projects/<number>/locations/global/workloadIdentityPools/github/providers/github` |
| `GCP_DEPLOY_SA` | printed above: `github-deploy@<project>.iam.gserviceaccount.com` |
| `GCP_REGION` | optional, default `asia-southeast1` |
| `BACKEND_SERVICE`, `DOCLING_SERVICE` | optional, defaults `money-agent` and `docling` |

No GitHub *secrets* are needed.

### 3d. Secrets

All secret values live in **one** Secret Manager secret, `BACKEND_ENV`, as `KEY=value` lines.
Secret Manager's free tier covers six active secret versions; one secret per key would need
sixteen. Cloud Run maps `BACKEND_ENV` to an env var and the server splits it into ordinary
environment variables at startup (`config.LoadBundle`). A variable that is set on its own wins over
the bundle, so a single key can still be mapped separately if ever needed.

Generate `BACKUP_KEY` and `SECRETS_KEY` with `openssl rand -base64 32` each. Keep offline copies of
both: backups can't be read without the first, nor members' statement-password details and the
linked mailboxes' Google tokens without the second.

Keys in the bundle:

| Secret | What it is | Needed |
| --- | --- | --- |
| `DATABASE_URL` | Neon owner role, direct (non-pooled) URL (migrations, system jobs) | yes |
| `APP_DATABASE_URL` | Neon `money_app_login` pooled URL (member requests, under row-level security) | yes |
| `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY` | R2 token scoped to the bucket | yes |
| `BACKUP_KEY` | encrypts the nightly `pg_dump` | yes |
| `SECRETS_KEY` | seals members' DOB/PAN/mobile for statement passwords, and linked mailboxes' Google refresh tokens | yes (without it no mailbox can be linked, and locked PDFs open only with a typed password) |
| `GOOGLE_OAUTH_CLIENT_ID`, `GOOGLE_OAUTH_CLIENT_SECRET` | the Google OAuth web client mailboxes sign in with (see *Email intake*) | yes, for email |
| `COMPOSIO_API_KEY`, `COMPOSIO_SPLITWISE_AUTH_CONFIG_ID` | Composio project key and Splitwise auth config `ac_...` | for Splitwise |
| `ANTHROPIC_API_KEY` | Claude API | at least one of Claude API / Bedrock |
| `BEDROCK_ACCESS_KEY_ID`, `BEDROCK_SECRET_ACCESS_KEY` | IAM user keys for Bedrock (or one `BEDROCK_API_KEY` instead) | see *Amazon Bedrock* |
| `WORKERS_AI_TOKEN` | Cloudflare API token with Workers AI read | for Qwen, embeddings, Whisper |
| `AI_GATEWAY_API_KEY` | Vercel AI Gateway key (optional `AI_GATEWAY_ZDR=1` line too) | see *Vercel AI Gateway* |
| `POSTHOG_API_KEY`, `POSTHOG_HOST` | PostHog project key `phc_...` and host (default `https://us.i.posthog.com`; EU: `https://eu.i.posthog.com`) | no; see *PostHog* |

```sh
# Write the KEY=value lines to a file outside the repo (drop the ones you don't use, e.g. the
# BEDROCK_ pair, or swap it for BEDROCK_API_KEY), then:
gcloud secrets create BACKEND_ENV --data-file=backend.env
gcloud secrets add-iam-policy-binding BACKEND_ENV --member serviceAccount:$RUN_SA \
  --role roles/secretmanager.secretAccessor
shred -u backend.env
SET_SECRETS=BACKEND_ENV=BACKEND_ENV:latest
```

To change a value, add a whole new version and destroy the old one, so only one version is ever
active (the free tier counts active versions):

```sh
gcloud secrets versions access latest --secret BACKEND_ENV > backend.env   # edit it, then
OLD=$(gcloud secrets versions list BACKEND_ENV --filter state=enabled --format 'value(name)' --limit 1)
gcloud secrets versions add BACKEND_ENV --data-file=backend.env && shred -u backend.env
gcloud run services update money-agent --region $REGION   # new instances read :latest
gcloud secrets versions destroy $OLD --secret BACKEND_ENV
```

### 3e. Create the two services (once)

The services are created once with Google's placeholder image and their full settings; the first
GitHub deploy swaps in the real image.

```sh
# docling: private, only the backend may call it
gcloud run deploy docling --image us-docker.pkg.dev/cloudrun/container/hello --region $REGION \
  --service-account $DOCLING_SA --no-allow-unauthenticated \
  --min-instances 0 --max-instances 1 --memory 4Gi --cpu 2 --timeout 600 --concurrency 2
gcloud run services add-iam-policy-binding docling --region $REGION \
  --member serviceAccount:$RUN_SA --role roles/run.invoker
DOCLING_URL=$(gcloud run services describe docling --region $REGION --format 'value(status.url)')

# backend
gcloud run deploy money-agent --image us-docker.pkg.dev/cloudrun/container/hello --region $REGION \
  --service-account $RUN_SA \
  --min-instances 0 --max-instances 2 --memory 512Mi --timeout 900 --allow-unauthenticated \
  --set-secrets "$SET_SECRETS"
URL=$(gcloud run services describe money-agent --region $REGION --format 'value(status.url)')
gcloud run services update money-agent --region $REGION --update-env-vars \
R2_ACCOUNT_ID=<cloudflare-account-id>,R2_BUCKET=money-agent,\
WORKERS_AI_ACCOUNT_ID=<cloudflare-account-id>,BEDROCK_REGION=ap-south-1,\
SCHEDULER_SA_EMAIL=money-scheduler@$PROJECT.iam.gserviceaccount.com,TICK_AUDIENCE=$URL/tick,\
DOCLING_URL=$DOCLING_URL,PUBLIC_URL=$URL,MIGRATE_ON_START=1,GOOGLE_OAUTH_REDIRECT_URL=$URL/gmail/callback
```

Then run both workflows once from the Actions tab (*ci* and *docling-image*, *Run workflow* on
`main`), or push to `main`. The backend comes up on the real image, applies any pending migrations
(`MIGRATE_ON_START=1`; an advisory lock keeps two instances from racing) and the deploy job checks
`$URL/health`. Cloud Run's front end answers `/healthz` itself on `run.app` URLs, so probe `/health`.

Plain environment variables of the backend:

| Variable | Value |
| --- | --- |
| `R2_ACCOUNT_ID`, `R2_BUCKET` | Cloudflare account id; bucket name. Without `R2_BUCKET` files go to `LOCAL_STORE_DIR` (local runs only) |
| `SCHEDULER_SA_EMAIL`, `TICK_AUDIENCE` | who may call `/tick`, and the audience its OIDC token carries (`<url>/tick`) |
| `DOCLING_URL` | the docling service URL; requests carry an ID token for it |
| `PUBLIC_URL` | the backend URL; Composio returns members to `PUBLIC_URL/splitwise/linked` |
| `GOOGLE_OAUTH_REDIRECT_URL` | `<url>/gmail/callback`, exactly as registered on the OAuth client |
| `GMAIL_BACKFILL_DAYS` | optional; how far back a newly linked mailbox is read (default 45) |
| `TAX_FEATURES` | optional; `on` turns tax calculations back on (tax rules, advance tax, harvest cards, the agent's tax tool). Off by default: holdings, sales, dividends, AIS and the CA data pack still work |
| `WORKERS_AI_ACCOUNT_ID` | Cloudflare account id, with the `WORKERS_AI_TOKEN` secret |
| `BEDROCK_REGION` | default `ap-south-1` |
| `MIGRATE_ON_START` | `1`: apply pending migrations at boot |
| `AMFI_NAV_URL` | optional; `off` stops the nightly NAV fetch |
| `COMPOSIO_SPLITWISE_TOOLKIT_VERSION`, `SPLITWISE_MCP_TOOL_*` | optional, see *Splitwise* |

`PORT` (Cloud Run) and `BEANCHECK_CMD` (the image) are set already. `DOCLING_NO_AUTH`,
`LOCAL_STORE_DIR`, `TEST_DATABASE_URL`, `BEANCHECK_PYTHON` and the `*_BASE_URL` overrides are for
local runs and tests only.

`--allow-unauthenticated` is deliberate: Cloud Run's IAM can't check phone signatures, so the service
does it itself. Every route except `/health`, `/healthz`, the static public pages (`/`, `/privacy`, `/terms`) and
`/devices/register` (which needs a one-time code) rejects unsigned requests, and `/tick` accepts only an OIDC token from the scheduler's
service account for the exact `TICK_AUDIENCE`.

### 3f. Custom domain: money.nitinsheth.com

The backend's public address is `https://money.nitinsheth.com` (DNS for nitinsheth.com is at
Hostinger). The Gmail consent screen needs it, and it keeps `PUBLIC_URL`, `TICK_AUDIENCE` and the
OAuth redirect stable if the service is ever recreated.

1. Verify the domain: [Search Console](https://search.google.com/search-console) → add a *Domain*
   property `nitinsheth.com` → add the `google-site-verification=...` TXT record it shows at
   Hostinger (host `@`) → *Verify*. Use the same Google account that owns the GCP project.
2. Cloud Run → **Domain mappings** (region asia-southeast1) → *Add mapping* → service `money-agent`
   → `money.nitinsheth.com`. It shows the DNS record to add, normally a `CNAME` for host `money`
   pointing at `ghs.googlehosted.com.` Add it at Hostinger. Google issues the certificate on its
   own, usually within an hour of the record resolving.
3. Point the backend and scheduler at the domain:

   ```sh
   D=https://money.nitinsheth.com
   gcloud run services update money-agent --region $REGION --update-env-vars \
     PUBLIC_URL=$D,TICK_AUDIENCE=$D/tick,GOOGLE_OAUTH_REDIRECT_URL=$D/gmail/callback
   gcloud scheduler jobs update http money-tick --location $REGION --uri $D/tick \
     --oidc-token-audience $D/tick
   ```

The CI deploy check still probes the `run.app` URL, which keeps working alongside the domain.

## 4. Scheduler

```sh
gcloud scheduler jobs create http money-tick --location $REGION --schedule '*/15 * * * *' \
  --uri https://<service-url>/tick --http-method POST \
  --oidc-service-account-email money-scheduler@$PROJECT.iam.gserviceaccount.com \
  --oidc-token-audience https://<service-url>/tick --attempt-deadline 600s
```

Jobs `/tick` runs: Gmail sync every 15 minutes per linked mailbox; Splitwise poll every 15 minutes
per linked member; assertion check and books check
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

Bedrock serves Claude Haiku 5.5 and Sonnet 5.5, billed to an AWS account. While the `anthropic`
provider is commented out in `backend/router/models.yaml`, Bedrock is the only route to Claude. It also
serves GPT-6 Luna and Sol (the GPT alternatives to Haiku and Sonnet), the
last route of gpt-oss-120b, and two cheap open-weights models for the JSON tasks (Nemotron Nano 3 30B,
Qwen3 Next 80B A3B, on demand in Mumbai). Every call takes the first route that is configured, inside
its budget and working. The `bedrock` provider's cap is `monthly_cap_usd` (USD 5 to start); a route
can also have its own cap (see docs/router.md).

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
                       "arn:aws:bedrock:::foundation-model/anthropic.claude-*",
                       "arn:aws:bedrock:*:*:inference-profile/global.openai.gpt-6-*",
                       "arn:aws:bedrock:*::foundation-model/openai.gpt-6-*",
                       "arn:aws:bedrock:::foundation-model/openai.gpt-6-*",
                       "arn:aws:bedrock:ap-south-1::foundation-model/openai.gpt-oss-120b-1:0",
                       "arn:aws:bedrock:ap-south-1::foundation-model/nvidia.nemotron-nano-3-30b",
                       "arn:aws:bedrock:ap-south-1::foundation-model/qwen.qwen3-next-80b-a3b"]},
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

## Vercel AI Gateway (optional AI provider)

One key reaches many vendors; every Vercel team gets USD 5 of free gateway credit a month, for the
models marked Free Credit on vercel.com/ai-gateway/models. Only those go in
`backend/router/models.yaml`: the gateway is the backup route of Gemma 4 26B and gpt-oss-120b (Workers
AI first, so it takes over when Workers AI is out of its daily neurons, errors or rate limits), and
the only route of GPT-5 nano, a cheap JSON backup. GPT-6 and the Qwen3 embeddings are not on the free
list and have no gateway route. The `vercel` provider cap is USD 5, the free credit, so it never
bills on its own.

Every call sets `providerOptions.gateway.disallowPromptTraining`, so the gateway only routes to
vendors that don't train on prompts (for Gemma it skips Novita, for example); a model with no such
vendor fails and the router moves on. `AI_GATEWAY_ZDR=1` also asks for zero data retention, which
Vercel offers to Pro teams or teams that bought credits: leave it off on a free Hobby team, where
calls asking for it may be refused. The "-free" promotional models (for example `nvidia/nemotron-3.5-lightning-free`)
may keep prompts for training and are deliberately not listed. System One models (Clef 2, Clef) and
Whisper stay Workers AI only.

1. vercel.com, signed in, **AI Gateway**, **API Keys**, **Create key**. Copy it once.
2. Add a line `AI_GATEWAY_API_KEY=<key>` to the `BACKEND_ENV` bundle (a new version of the same
   secret, then disable the old version to stay inside the free six) and redeploy.
3. Check `model_call` for rows with provider `vercel` after the next Workers AI outage, and the
   gateway's own usage page for credit left.

## PostHog (usage, errors, AI calls)

Optional; nothing is sent until `POSTHOG_API_KEY` is in `BACKEND_ENV`. The backend sends
`$exception` for 5xx responses (with route and member), 4xx responses on a known route as warnings
(`$exception_level` warning; 409 and unmatched paths left out), panics, Error logs and failed /tick
jobs; `job_run` per job; and LLM analytics: every model call is an `$ai_generation` (model,
provider, task, tokens, cost, latency, outcome, HTTP status, tools offered and called, stop reason),
grouped by `$ai_trace_id` under one `$ai_trace` per request (`POST /ask`), tick job (`job:gmail_sync`)
or lone router call (`task:...`), with each tool the agent ran as an `$ai_span`. Prompts and answers
are not sent unless `POSTHOG_AI_CONTENT` is `chat` (Ask and other tool conversations only) or `all`;
what goes is the router's redacted input and the model's answer. Events queued during a request are
sent before it returns (Cloud Run throttles the CPU after a response), and a failed send is logged
at Warn as `posthog send failed`. Phones fetch the key from `GET /telemetry` after a
sync, then send screens (`$screen`), card events (`card_shown`, `card_tap`, `card_chip`, ...: kind
and time to act only), `ask_sent`, `dictation_sent` and crashes. No amounts, payees, SMS, mail or
typed words leave either side; error text passes through a scrubber (`telemetry.Scrub`,
`core/telemetry/Scrub.kt`). Session replay, surveys, tap autocapture and deep links are off.

1. posthog.com, sign up (US or EU cloud), create a project. **Project settings → Project API key**
   (`phc_...`). It is a write-only key, so the backend hands it to phones.
2. Project settings: turn **Session replay** off, **Exception autocapture** on (phones need it), and
   **Discard client IP data** on.
3. Add `POSTHOG_API_KEY=<phc key>` (and `POSTHOG_HOST=https://eu.i.posthog.com` for the EU cloud) to
   the `BACKEND_ENV` bundle as a new version, disable the old version, redeploy. Phones pick it up
   at their next sync (within 6 hours, or on the next app start after one).
4. Check: Activity shows `job_run` within 15 minutes; LLM analytics shows `$ai_generation`.
   `model_call` stays the source of truth for spend.

## Email intake

The backend reads the household's mailboxes through the Gmail API. Anyone in the household signs a
mailbox in with Google from the app (Settings → Email) as often as needed: personal `@gmail.com`
accounts, Workspace accounts, a family account with one alias per member, shared subscription
mailboxes. Only the read-only Gmail scope is asked for.

### Owner: one-time Google Cloud setup

The OAuth app is **External** and **published to production without verification**: some mail lives
on `@gmail.com` accounts, which an Internal (Workspace-only) app can't sign in, and an app left in
*Testing* loses its refresh tokens every 7 days. An unverified app is fine for a household: Google
shows a "Google hasn't verified this app" screen (choose *Advanced*, then *Go to ...*) and allows up
to 100 users over the project's lifetime. Gmail read-only is a *restricted* scope, so verification
(with a security assessment) would only be needed to go beyond that.

1. Enable the Gmail API in the project (`money-agent-516722`):

   ```sh
   gcloud services enable gmail.googleapis.com --project money-agent-516722
   ```

2. Console → **Google Auth Platform** → *Get started* (or **Branding** if it exists already): app
   name (e.g. "Money agent"), your support email, **Audience: External**, your contact email. Agree
   and create.
3. **Branding**: application home page `https://money.nitinsheth.com/`, privacy policy
   `https://money.nitinsheth.com/privacy`, terms `https://money.nitinsheth.com/terms` (the backend
   serves these three pages without sign-in), and authorized domain `nitinsheth.com`. Google won't
   publish the app until these links are on a domain verified in Search Console, so do *Custom
   domain* below first. A `run.app` URL can't be an authorized domain.
4. **Data Access** → *Add or remove scopes* → filter for `gmail.readonly`, tick
   `https://www.googleapis.com/auth/gmail.readonly` → *Update* → *Save*. Add nothing else.
5. **Audience** → *Publishing status* → **Publish app** → confirm "In production". Ignore the prompt
   to submit for verification. (Test users don't matter once published.)
6. **Clients** → *Create client* → type **Web application**, name "money-agent backend". Under
   *Authorized redirect URIs* add exactly `https://money.nitinsheth.com/gmail/callback` (the same
   value as `GOOGLE_OAUTH_REDIRECT_URL`). Create, then copy the client id and secret (Google shows
   the secret once; don't commit it). Add them to the `BACKEND_ENV` bundle as
   `GOOGLE_OAUTH_CLIENT_ID=...` and `GOOGLE_OAUTH_CLIENT_SECRET=...` lines (new secret version,
   then destroy the old one), and set `GOOGLE_OAUTH_REDIRECT_URL` on the service.
7. Workspace mailboxes only: if the Workspace admin console restricts third-party apps (Security →
   Access and data control → API controls → App access control), mark this client id as *Trusted*.
   Personal Gmail accounts need nothing.

To link the first mailbox before the app is set up: `moneyctl gmail-link -member 1` (add `-shared`
for a household mailbox) prints a sign-in URL that works for 30 minutes.

### How mail is read

1. Each mailbox is a `gmail_connection`: whose mail it is by default (a member, or the household when
   shared), a label, and aliases (`gmail_alias`) that hand mail addressed to an alias (To, Cc,
   Delivered-To, also with a `+tag`) to a member. Anyone in the household can link, relabel, re-own,
   remove a mailbox and edit its aliases (`GET /gmail/mailboxes`, `POST /gmail/link`,
   `PUT/DELETE /gmail/mailboxes/{id}`).
2. The refresh token is sealed with `SECRETS_KEY`. Removing a mailbox revokes it at Google. If Google
   refuses it later (password change, access removed), the mailbox goes *expired* and a
   `gmail_relink` card asks for a new sign-in; signing the same address in again keeps its settings.
3. `/tick` runs `gmail_sync` per mailbox: new message ids from Gmail's history (and, once, everything
   from the last `GMAIL_BACKFILL_DAYS`), then a first pass over headers only. Sender rules
   (`/email/senders`, always/never, by address or domain) and the registry's `sender_ids` decide
   first; then Gmail's labels (spam, sent, social, forums and promotions are skipped), money words in
   the subject, known bank and broker domains, and personal senders. What is still open goes to the
   `email_triage` model task as redacted "sender | subject" lines, 25 at a time. Only kept mail is
   fetched in full; skipped mail leaves nothing behind (not even its id once the batch is done).
4. Kept mail goes through the email intake as before: the raw message in R2
   (`mail/raw/<sha256>.eml`, never expire this prefix), one `raw_event` (source `email`) with the
   redacted text, `email_message` kind `alert` (read by the P2 parsers) or `other` (bookings, payouts,
   bills), or `statement` when it carries one. Statement attachments are unlocked with passwords built
   from the email's hint and the household's stored details (`moneyctl set-member-secrets`), matched
   to the registry account by last four digits or sender domain, and imported.
5. A statement that can't be opened or matched opens an inbox item (`statement_locked`,
   `statement_unmatched`, `statement_unreadable`); the member answers with
   `POST /email/attachments/{id}/import` and `{"account_id": ..., "password": ...}`. Locked statements
   are retried by `/tick` once someone saves their details; PDFs whose text layer doesn't add up wait
   for docling there too.

## Docling (PDF fallback)

A separate Cloud Run service built from `docling/`, used only when a PDF's text layer doesn't parse
or doesn't add up. The image carries every model, so it never downloads anything at runtime (the
`docling-image` workflow proves it by converting a PDF with networking off before it deploys). It
needs memory for the models and isn't public: only the backend's service account may call it. It is
created in section 3e and deployed by `docling.yml` on every change under `docling/`.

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

   If you added them now, map them onto the service with
   `gcloud run services update money-agent --region $REGION --update-secrets COMPOSIO_API_KEY=COMPOSIO_API_KEY:latest,COMPOSIO_SPLITWISE_AUTH_CONFIG_ID=COMPOSIO_SPLITWISE_AUTH_CONFIG_ID:latest`.
   `PUBLIC_URL` (set in section 3e) matters here: after consent Composio sends the browser to `PUBLIC_URL/splitwise/linked`,
   which finishes the link at once. Without it Composio shows its own page and the link finishes on
   the app's next status check or the next `/tick`.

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
store its API key as a secret (e.g. a `SPLITWISE_TOKEN_KAIRAV` line in `BACKEND_ENV`) and link with
`moneyctl link-splitwise -member 1 -token-env SPLITWISE_TOKEN_KAIRAV`.

*Legacy:* connections linked earlier with a hand-made MCP gateway URL + key
(`link-splitwise -mcp-url-env VAR -mcp-key-env VAR`, secrets `SPLITWISE_MCP_URL_<NAME>` /
`SPLITWISE_MCP_KEY_<NAME>`) keep working; link those members through Composio and drop the secrets.

## Home machine

Pull `backups/` and `books/` from R2 nightly (e.g. `rclone sync r2:money-agent ~/money-agent-backup`).
Restore: `moneyctl decrypt-backup -in X.dump.enc -out X.dump && pg_restore -d <db> X.dump`.
