import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { parse } from 'yaml';

test('Platform contracts describe the session cookie issued by the host', () => {
  for (const [file, key] of [
    ['platform.openapi.yaml', 'applicationSession'],
    ['admin.openapi.json', 'session'],
    ['eligibility.openapi.json', 'session'],
  ]) {
    const contents = readFileSync(new URL(`../contracts/${file}`, import.meta.url), 'utf8');
    const contract = file.endsWith('.json') ? JSON.parse(contents) : parse(contents);
    const { type, name, in: location } = contract.components.securitySchemes[key];
    assert.deepEqual({ type, name, location }, {
      type: 'apiKey', name: 'stuhelper_auth_session', location: 'cookie',
    }, file);
  }
});
