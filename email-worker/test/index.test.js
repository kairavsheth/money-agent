import { test } from "node:test";
import assert from "node:assert/strict";
import worker, { sign, sha256Hex, handle } from "../src/index.js";

const SECRET = "test-secret";
const NOW = 1764720000 * 1000;
const deps = (fetch) => ({ fetch, now: () => NOW, log: () => {} });

function msg(body = "hello", over = {}) {
  const bytes = new TextEncoder().encode(body);
  const m = {
    from: "A@B.C", to: "Kairav@Mail.Example.in", rawSize: bytes.length,
    raw: new ReadableStream({ start(c) { c.enqueue(bytes); c.close(); } }),
    rejected: null,
    setReject(r) { this.rejected = r; },
    ...over,
  };
  return m;
}
function env(over = {}) {
  const e = { EMAIL_INGEST_SECRET: SECRET, INGEST_URL: "https://x.test/ingest/email", puts: [],
    MAIL: { put: async (...a) => { e.puts.push(a); } }, ...over };
  return e;
}
const resp = (status) => async () => new Response(null, { status });

test("test vector", async () => {
  const sha = await sha256Hex(new TextEncoder().encode("hello"));
  assert.equal(sha, "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824");
  assert.equal(await sign(SECRET, "1764720000", "a@b.c", "kairav@mail.example.in", sha),
    "1ebd942a3588c8be33adb3737d5ad9cb42f21dd5487488c6340c84ab667fc8c2");
});

test("success posts exact headers and body, lowercased addresses", async () => {
  const calls = [];
  const m = msg(), e = env();
  await handle(m, e, deps(async (url, init) => { calls.push([url, init]); return new Response("ok"); }));
  const [url, init] = calls[0];
  assert.equal(url, e.INGEST_URL);
  assert.equal(init.method, "POST");
  assert.equal(new TextDecoder().decode(init.body), "hello");
  assert.deepEqual(init.headers, {
    "Content-Type": "message/rfc822",
    "X-Email-Timestamp": "1764720000",
    "X-Email-Signature": "1ebd942a3588c8be33adb3737d5ad9cb42f21dd5487488c6340c84ab667fc8c2",
    "X-Envelope-From": "a@b.c",
    "X-Envelope-To": "kairav@mail.example.in",
    "X-Content-SHA256": "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
  });
  assert.ok(init.signal);
  assert.equal(e.puts.length, 0);
  assert.equal(m.rejected, null);
});

test("422 rejects and does not park", async () => {
  const m = msg(), e = env();
  await handle(m, e, deps(resp(422)));
  assert.equal(m.rejected, "Unknown recipient");
  assert.equal(e.puts.length, 0);
});

for (const status of [500, 401, 400]) {
  test(`${status} parks with key and metadata`, async () => {
    const m = msg(), e = env();
    await handle(m, e, deps(resp(status)));
    assert.equal(m.rejected, null);
    const [key, body, opts] = e.puts[0];
    assert.equal(key, "mail/pending/1764720000-2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824.eml");
    assert.equal(new TextDecoder().decode(body), "hello");
    assert.deepEqual(opts, {
      httpMetadata: { contentType: "message/rfc822" },
      customMetadata: { envelope_from: "a@b.c", envelope_to: "kairav@mail.example.in",
        received_at: "2025-12-03T00:00:00.000Z" },
    });
  });
}

test("network error parks", async () => {
  const e = env();
  await handle(msg(), e, deps(async () => { throw new TypeError("fetch failed"); }));
  assert.equal(e.puts.length, 1);
});

test("timeout parks", async () => {
  const e = env({ INGEST_TIMEOUT_MS: "20" });
  // AbortSignal.timeout timers are unref'd in Node, so hold the loop open with a ref'd timer.
  const keepAlive = setTimeout(() => {}, 1000);
  await handle(msg(), e, deps((url, init) => new Promise((_, rej) =>
    init.signal.addEventListener("abort", () => rej(init.signal.reason)))));
  clearTimeout(keepAlive);
  assert.equal(e.puts.length, 1);
});

test("missing config parks without posting", async () => {
  for (const missing of ["EMAIL_INGEST_SECRET", "INGEST_URL"]) {
    const e = env({ [missing]: undefined });
    let called = false;
    await handle(msg(), e, deps(async () => { called = true; return new Response(); }));
    assert.equal(called, false);
    assert.equal(e.puts.length, 1);
  }
});

test("oversize rejects before reading", async () => {
  const m = msg("hello", { rawSize: 25 * 1024 * 1024 + 1 }), e = env();
  await handle(m, e, deps(resp(200)));
  assert.equal(m.rejected, "Message too large");
  assert.equal(e.puts.length, 0);
  assert.equal(m.raw.locked, false);
});

test("R2 failure rethrows", async () => {
  const e = env({ MAIL: { put: async () => { throw new Error("r2 down"); } } });
  await assert.rejects(handle(msg(), e, deps(resp(500))), /r2 down/);
});

test("default export email() delegates", async () => {
  const e = env({ INGEST_URL: undefined });
  await worker.email(msg(), e, {});
  assert.equal(e.puts.length, 1);
});
