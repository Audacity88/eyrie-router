import assert from "node:assert/strict";
import test from "node:test";

import { asJSON, BACKEND_DOWN } from "../src/components/picker/pickerApi.ts";

const res = (status, body, type = "application/json") => new Response(body, { status, headers: { "Content-Type": type } });

test("a 200 JSON answer is returned", async () => {
  assert.deepEqual(await asJSON(res(200, '{"a":1}')), { a: 1 });
});

test("a 200 that isn't JSON says the backend is down (review #581 a)", async () => {
  await assert.rejects(asJSON(res(200, "<!doctype html><html></html>", "text/html")), { message: BACKEND_DOWN });
  await assert.rejects(asJSON(res(200, "")), { message: BACKEND_DOWN });
});

test("errors keep the server's message, and an HTML error page says backend down", async () => {
  await assert.rejects(asJSON(res(503, '{"error":"picker unavailable"}')), { message: "picker unavailable" });
  await assert.rejects(asJSON(res(500, '{"other":1}')), { message: "HTTP 500" });
  await assert.rejects(asJSON(res(502, "<html>Bad Gateway</html>", "text/html")), { message: BACKEND_DOWN });
});
