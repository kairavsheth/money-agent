// Cloudflare Email Worker: hands each routed message to the backend, parking it in R2 on failure.
// Privacy: never log content, subjects or addresses. The sha is the only identifier logged.

const MAX_BYTES = 25 * 1024 * 1024;
const enc = new TextEncoder();

const hex = (buf) =>
  [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, "0")).join("");

export async function sha256Hex(bytes) {
  return hex(await crypto.subtle.digest("SHA-256", bytes));
}

// HMAC-SHA256(secret, ts \n from \n to \n sha), hex-encoded. The backend verifies the same string.
export async function sign(secret, ts, from, to, sha) {
  const key = await crypto.subtle.importKey(
    "raw", enc.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["sign"],
  );
  const data = enc.encode(`${ts}\n${from}\n${to}\n${sha}`);
  return hex(await crypto.subtle.sign("HMAC", key, data));
}

// Park the raw mail for the backend's /tick to drain. Throws if R2 fails, so delivery is retried.
async function park(env, raw, ts, sha, from, to) {
  await env.MAIL.put(`mail/pending/${ts}-${sha}.eml`, raw, {
    httpMetadata: { contentType: "message/rfc822" },
    customMetadata: {
      envelope_from: from,
      envelope_to: to,
      received_at: new Date(Number(ts) * 1000).toISOString(),
    },
  });
}

export async function handle(message, env, deps = {}) {
  const doFetch = deps.fetch ?? fetch;
  const now = deps.now ?? (() => Date.now());
  const log = deps.log ?? console.log;

  if (message.rawSize > MAX_BYTES) {
    message.setReject("Message too large");
    return;
  }

  const raw = new Uint8Array(await new Response(message.raw).arrayBuffer());
  const from = message.from.toLowerCase();
  const to = message.to.toLowerCase();
  const sha = await sha256Hex(raw);
  const ts = String(Math.floor(now() / 1000));

  if (!env.EMAIL_INGEST_SECRET || !env.INGEST_URL) {
    log(`ingest: config error, parking sha=${sha}`);
    await park(env, raw, ts, sha, from, to);
    return;
  }

  let reason;
  try {
    const signature = await sign(env.EMAIL_INGEST_SECRET, ts, from, to, sha);
    const res = await doFetch(env.INGEST_URL, {
      method: "POST",
      body: raw,
      headers: {
        "Content-Type": "message/rfc822",
        "X-Email-Timestamp": ts,
        "X-Email-Signature": signature,
        "X-Envelope-From": from,
        "X-Envelope-To": to,
        "X-Content-SHA256": sha,
      },
      signal: AbortSignal.timeout(Number(env.INGEST_TIMEOUT_MS) || 60000),
    });
    if (res.status >= 200 && res.status < 300) {
      log(`ingest: ok status=${res.status} sha=${sha}`);
      return;
    }
    if (res.status === 422) {
      // Backend does not know this recipient address.
      log(`ingest: unknown recipient sha=${sha}`);
      message.setReject("Unknown recipient");
      return;
    }
    reason = `status=${res.status}`;
  } catch (err) {
    reason = `error=${err?.name ?? "Error"}`;
  }
  log(`ingest: failed ${reason}, parking sha=${sha}`);
  await park(env, raw, ts, sha, from, to);
}

export default {
  async email(message, env, ctx) {
    await handle(message, env);
  },
};
