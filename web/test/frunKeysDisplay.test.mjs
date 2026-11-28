import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

test('FRUNKeys settings describes immediate picker and commander key pickup', () => {
 const source = readFileSync(new URL('../src/components/ApiKeysSection.tsx', import.meta.url), 'utf8');
 assert.ok(source.includes('Model Picker and commander use saved keys immediately. Running agents need a restart.'));
 assert.ok(source.includes('{entry.masked_key}'));
});

test('FRUNKeys onboarding renders only the masked key supplied by the API', () => {
 const source = readFileSync(new URL('../src/components/ApiKeyForm.tsx', import.meta.url), 'utf8');
 assert.ok(source.includes('{existing.masked_key}'));
 assert.doesNotMatch(source, /existing\.(?:key|api_key)\b/);
 const phases = readFileSync(new URL('../src/components/phases/FrameworksPhase.tsx', import.meta.url), 'utf8');
 assert.ok(phases.includes('?.masked_key}'));
});
