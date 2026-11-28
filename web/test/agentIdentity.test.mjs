import assert from "node:assert/strict";
import test from "node:test";

import { agentRef, findAgentByRef } from "../src/lib/agentIdentity.ts";

test("duplicate native and display names are selectable by their instance IDs", () => {
  const agents = [
    { name: "zeroclaw", display_name: "Same Name", instance_id: "discovered-one" },
    { name: "zeroclaw", display_name: "Same Name", instance_id: "discovered-two" },
  ];
  assert.equal(findAgentByRef(agents, "zeroclaw"), undefined);
  assert.equal(findAgentByRef(agents, "Same Name"), undefined);
  assert.equal(findAgentByRef(agents, "discovered-one"), agents[0]);
  assert.equal(findAgentByRef(agents, "discovered-two"), agents[1]);
  assert.notEqual(agentRef(agents[0]), agentRef(agents[1]));
  agents[0].name = "renamed";
  assert.equal(agentRef(agents[0]), "discovered-one");
});

test("unique old name links work while ID/name collisions fail closed", () => {
  const agents = [{ name: "native", instance_id: "managed-id" }];
  assert.equal(findAgentByRef(agents, "native"), agents[0]);
  assert.equal(agentRef({ name: "manual" }), "manual");
  assert.equal(findAgentByRef(agents, undefined), undefined);
  agents.push({ name: "managed-id", instance_id: "other" });
  assert.equal(findAgentByRef(agents, "managed-id"), undefined);
});
