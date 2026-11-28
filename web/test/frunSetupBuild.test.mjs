import assert from "node:assert/strict";
import test from "node:test";
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, rmSync, existsSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";

const needsMake = existsSync("/usr/bin/make") ? false : "requires /usr/bin/make (see docs/KNOWN_ISSUES.md)";
const makefile = fileURLToPath(new URL("../../Makefile", import.meta.url));

function webBuild(t, { pathNode, nvmNodes = [], dependencies = true }) {
  const dir = mkdtempSync(join(tmpdir(), "frun-node-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const bin = join(dir, "bin");
  const home = join(dir, "home");
  const marker = join(dir, "built");
  mkdirSync(bin);
  mkdirSync(home);
  mkdirSync(join(dir, "web", dependencies ? "node_modules" : "empty"), { recursive: true });
  const script = (path, body) => writeFileSync(path, `#!/bin/sh\n${body}\n`, { mode: 0o755 });
  script(join(bin, "go"), "echo /unused");
  symlinkSync("/bin/mkdir", join(bin, "mkdir"));
  script(join(bin, "npm"), 'node -v > "$FRUN_NODE_MARKER"');
  if (pathNode) script(join(bin, "node"), `echo ${pathNode}`);
  for (const version of nvmNodes) {
    const nvmBin = join(home, ".nvm", "versions", "node", version, "bin");
    mkdirSync(nvmBin, { recursive: true });
    script(join(nvmBin, "node"), `echo ${version}`);
    script(join(nvmBin, "npm"), 'node -v > "$FRUN_NODE_MARKER"');
  }
  const result = spawnSync("/usr/bin/make", ["-s", "-f", makefile, "web"], {
    cwd: dir, encoding: "utf8",
    env: { ...process.env, HOME: home, PATH: bin, FRUN_NODE_MARKER: marker },
  });
  return { ...result, version: existsSync(marker) ? readFileSync(marker, "utf8").trim() : null, dir };
}

test("FRUNSetup web build prefers any supported PATH Node over nvm", { skip: needsMake }, (t) => {
  for (const pathNode of ["v22.0.0", "v23.5.0", "v24.1.0"]) {
    const result = webBuild(t, { pathNode, nvmNodes: ["v22.9.0"] });
    assert.equal(result.status, 0, result.stderr);
    assert.equal(result.version, pathNode);
  }
});

test("FRUNSetup web build falls back to supported nvm Node for old or absent PATH Node", { skip: needsMake }, (t) => {
  for (const pathNode of ["v20.19.0", undefined]) {
    const result = webBuild(t, { pathNode, nvmNodes: ["v18.0.0", "v24.1.0"] });
    assert.equal(result.status, 0, result.stderr);
    assert.equal(result.version, "v24.1.0");
  }
});

test("FRUNSetup web build rejects unsupported or absent Node before npm", { skip: needsMake }, (t) => {
  for (const pathNode of ["v20.19.0", undefined, "unparseable"]) {
    const result = webBuild(t, { pathNode, nvmNodes: ["v18.0.0"] });
    assert.notEqual(result.status, 0);
    assert.match(result.stderr, /Eyrie's web build needs Node 22 or newer; found /);
    assert.ok(result.stderr.includes(pathNode || "not installed"));
    assert.equal(result.version, null);
  }
});

test("FRUNSetup web build retains dependency-free placeholder path without Node", { skip: needsMake }, (t) => {
  const result = webBuild(t, { dependencies: false });
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /Skipping web build/);
  assert.match(readFileSync(resolve(result.dir, "web/dist/index.html"), "utf8"), /Dashboard not built/);
  assert.equal(result.version, null);
});
