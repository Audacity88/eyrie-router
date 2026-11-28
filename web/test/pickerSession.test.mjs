import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import test from "node:test";
import { openPickerSession, pickerDecisionHeaders } from "../src/components/picker/session.ts";

const storageKey = "eyrie-picker-decision";
const credential = randomBytes(32).toString("base64url");
const expires_at = new Date(Date.now() + 600_000).toISOString();
function memoryStorage() {
  const data = new Map();
  return {
    getItem: (key) => data.get(key) ?? null,
    setItem: (key, value) => data.set(key, value),
    removeItem: (key) => data.delete(key),
  };
}
function sessionResponse() {
  return new Response(JSON.stringify({ credential, expires_at }), { status: 200 });
}

test("a trusted launch removes its fragment before exchanging it for a port-scoped browser session", async () => {
  const old = globalThis.fetch;
  const bootstrap = randomBytes(32).toString("base64url");
  const events = [];
  const browser = {
    location: { pathname: "/picker", search: "?view=team", hash: `#picker_session=${bootstrap}&tab=results` },
    localStorage: memoryStorage(),
    history: { state: null, replaceState: (_state, _title, url) => events.push({ url }) },
  };
  globalThis.fetch = async (route, options) => {
    assert.deepEqual(events, [{ url: "/picker?view=team#tab=results" }]);
    assert.equal(route, "/api/picker/workers/session");
    assert.equal(options.method, "POST");
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    assert.equal(options.cache, "no-store");
    assert.equal(options.headers["Content-Type"], "application/json");
    assert.equal(JSON.parse(options.body).bootstrap, bootstrap);
    return sessionResponse();
  };
  try {
    await openPickerSession(browser);
    assert.equal(Object.keys(pickerDecisionHeaders(browser.localStorage)).length, 1);
  }
  finally { globalThis.fetch = old; }
});

test("plain browser visits cannot request a decision credential", async () => {
  const old = globalThis.fetch;
  globalThis.fetch = () => { throw new Error("unexpected session request"); };
  try {
    await openPickerSession({ location: { hash: "" }, history: {} });
    await openPickerSession({ location: { hash: "#tab=results" }, history: {} });
  } finally { globalThis.fetch = old; }
});

test("failed exchanges discard the capability and show only the recovery action", async () => {
  const old = globalThis.fetch;
  const bootstrap = randomBytes(32).toString("base64url");
  const browser = {
    location: { pathname: "/picker", search: "", hash: `#picker_session=${bootstrap}` },
    localStorage: memoryStorage(),
    history: { state: null, replaceState: (_state, _title, url) => assert.equal(url, "/picker") },
  };
  try {
    for (const fail of [false, true]) {
      globalThis.fetch = async () => {
        if (fail) throw new Error(bootstrap);
        return new Response(bootstrap, { status: 403 });
      };
      await assert.rejects(openPickerSession(browser), (error) => {
        assert.equal(error.message.includes(bootstrap), false);
        assert.match(error.message, /Open approval session/);
        return true;
      });
    }
  } finally { globalThis.fetch = old; }
});

test("the canonical approval page retains its request ID while consuming the launch fragment", async () => {
  const old = globalThis.fetch;
  const bootstrap = randomBytes(32).toString("base64url");
  const browser = {
    location: { pathname: "/picker/approval", search: "?approval_id=request-A", hash: `#picker_session=${bootstrap}` },
    localStorage: memoryStorage(),
    history: { state: null, replaceState: (_state, _title, url) => assert.equal(url, "/picker/approval?approval_id=request-A") },
  };
  globalThis.fetch = async (route, options) => {
    assert.equal(route, "/api/picker/workers/session");
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    assert.equal(options.cache, "no-store");
    assert.deepEqual(JSON.parse(options.body), { bootstrap });
    return sessionResponse();
  };
  try {
    await openPickerSession(browser);
    assert.equal(Object.keys(pickerDecisionHeaders(browser.localStorage)).length, 1);
  }
  finally { globalThis.fetch = old; }
});


test("a collected cookie and a different port's browser storage grant no authority", async () => {
  const old = globalThis.fetch;
  const dashboard = memoryStorage();
  const otherPort = memoryStorage();
  globalThis.fetch = async () => sessionResponse();
  try {
    await openPickerSession({
      location: { pathname: "/picker", search: "", hash: `#picker_session=${randomBytes(32).toString("base64url")}` },
      history: { state: null, replaceState() {} }, localStorage: dashboard,
    });
    assert.deepEqual(pickerDecisionHeaders(dashboard), { "X-Eyrie-Picker-Decision": credential });
    assert.deepEqual(pickerDecisionHeaders(otherPort), {});
    assert.deepEqual(pickerDecisionHeaders(dashboard), { "X-Eyrie-Picker-Decision": credential }); // Refresh or another same-origin tab.
  } finally { globalThis.fetch = old; }
});

test("expired, malformed, and inaccessible browser storage fail closed", () => {
  for (const value of ["broken JSON", "null", JSON.stringify({ credential, expires_at: new Date().toISOString() }),
    JSON.stringify({ credential: "invalid", expires_at }), JSON.stringify({ credential, expires_at: "invalid" })]) {
    const storage = memoryStorage();
    storage.setItem(storageKey, value);
    assert.deepEqual(pickerDecisionHeaders(storage), {});
    assert.equal(storage.getItem(storageKey), null);
  }
  assert.deepEqual(pickerDecisionHeaders({ getItem() { throw new Error("storage disabled"); } }), {});
});

test("failed or invalid exchanges remove prior authority without storing the bootstrap", async () => {
  const old = globalThis.fetch;
  const bootstrap = randomBytes(32).toString("base64url");
  try {
    for (const response of [new Response(null, { status: 403 }), new Response("null", { status: 200 }),
      new Response(JSON.stringify({ credential, expires_at: new Date().toISOString() }), { status: 200 }),
      new Response(JSON.stringify({ credential: "invalid", expires_at }), { status: 200 })]) {
      const storage = memoryStorage();
      storage.setItem(storageKey, JSON.stringify({ credential, expires_at }));
      globalThis.fetch = async () => response;
      await assert.rejects(openPickerSession({
        location: { pathname: "/picker", search: "", hash: `#picker_session=${bootstrap}` },
        history: { state: null, replaceState() {} }, localStorage: storage,
      }), /Open approval session/);
      assert.equal(storage.getItem(storageKey), null);
    }
  } finally { globalThis.fetch = old; }
});
