import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { linkSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, truncateSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';

const expected = 'a'.repeat(40);
const template = readFileSync(new URL('../../docs/testing/SESSION_BROWSER_EVIDENCE_TEMPLATE.json', import.meta.url));

function fixture(fn) {
  const directory = mkdtempSync(join(tmpdir(), 'zillbill-record-input-'));
  try {
    fn(directory, join(directory, 'record.json'));
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

function runBoth(directory, path, status) {
  const commands = [
    ['validate-deployed-evidence.mjs', [path, expected, '--require-full']],
    ['verify-deployed-evidence-artifacts.mjs', [path, expected, directory, '--require-full']]
  ];
  const digests = [];
  for (const [name, args] of commands) {
    const script = fileURLToPath(new URL('../' + name, import.meta.url));
    const result = spawnSync(process.execPath, [script, ...args], { encoding: 'utf8', timeout: 10000 });
    assert.equal(result.error, undefined);
    assert.equal(result.status, status, result.stderr);
    assert.ok(!(result.stdout + result.stderr).includes(directory));
    if (status === 1) {
      assert.equal(result.stdout, '');
      assert.match(result.stderr, /^(Invalid evidence field: record\.readOrParse|Artifact integrity failed: record)\n$/);
    } else {
      const parsed = JSON.parse(result.stdout);
      assert.equal(parsed.reviewScope, 'B01-B12');
      assert.equal(parsed.independentAcceptance, 'NOT RUN');
      assert.equal(parsed.releaseReadiness, 'NOT READY');
      assert.match(parsed.recordSha256, /^[0-9a-f]{64}$/);
      assert.equal(parsed.recordSha256, createHash('sha256').update(readFileSync(path)).digest('hex'));
      digests.push(parsed.recordSha256);
    }
  }
  return digests;
}

test('both CLIs accept the blank full template as NOT RUN', () => fixture((dir, file) => {
  writeFileSync(file, template);
  runBoth(dir, file, 2);
}));

test('both CLIs reject missing, empty and directory records', () => fixture((dir, file) => {
  runBoth(dir, file, 1);
  writeFileSync(file, '');
  runBoth(dir, file, 1);
  rmSync(file);
  mkdirSync(file);
  runBoth(dir, file, 1);
}));

test('both CLIs reject linked records while accepting regular input', () => fixture((dir, file) => {
  const source = join(dir, 'original.json');
  writeFileSync(source, template);
  symlinkSync(source, file);
  runBoth(dir, file, 1);
  rmSync(file);
  linkSync(source, file);
  runBoth(dir, file, 1);
  rmSync(file);
  runBoth(dir, source, 2);
}));

test('both CLIs enforce the same 64 KiB record bound', () => fixture((dir, file) => {
  assert.ok(template.length < 65536);
  writeFileSync(file, Buffer.concat([template, Buffer.alloc(65536 - template.length, 0x20)]));
  runBoth(dir, file, 2);
  truncateSync(file, 65537);
  runBoth(dir, file, 1);
}));

test('both CLIs reject invalid JSON and malformed UTF-8 without echoing input', () => fixture((dir, file) => {
  writeFileSync(file, 'DO-NOT-ECHO synthetic malformed record');
  runBoth(dir, file, 1);
  const record = JSON.parse(template.toString('utf8'));
  record.deployment.environmentLabel = 'disposable-FIXTUREBYTE';
  const json = JSON.stringify(record);
  const [prefix, suffix] = json.split('FIXTUREBYTE');
  writeFileSync(file, Buffer.concat([Buffer.from(prefix), Buffer.from([0xff]), Buffer.from(suffix)]));
  runBoth(dir, file, 1);
}));

test('both CLIs bind output to the exact record snapshot without changing acceptance', () => fixture((dir, file) => {
  writeFileSync(file, template);
  const first = runBoth(dir, file, 2);
  assert.equal(first.length, 2);
  assert.equal(first[0], first[1]);
  // A harmless byte-only change still identifies a different reviewed snapshot.
  writeFileSync(file, Buffer.concat([template, Buffer.from(' ')]));
  const second = runBoth(dir, file, 2);
  assert.equal(second[0], second[1]);
  assert.notEqual(first[0], second[0]);
}));

test('both offline CLIs reject repeated field names in a synthetic manifest', () => fixture((dir, file) => {
  const json = template.toString('utf8');
  assert.ok(json.includes('"schemaVersion": 2'));
  assert.ok(json.includes('"status": "NOT RUN"'));
  writeFileSync(file, json.replace('"schemaVersion": 2', '"schemaVersion": 2, "schemaVersion": 2'));
  runBoth(dir, file, 1);
  writeFileSync(file, json.replace('"status": "NOT RUN"', '"status": "NOT RUN", "status": "NOT RUN"'));
  runBoth(dir, file, 1);
}));

test('both offline CLIs recognize equivalent escaped member names', () => fixture((dir, file) => {
  const json = template.toString('utf8');
  // Use the same literal field and value to isolate input-ambiguity behavior.
  writeFileSync(file, json.replace('"schemaVersion": 2', '"schemaVersion": 2, "\\u0073chemaVersion": 2'));
  runBoth(dir, file, 1);
  writeFileSync(file, json.replace('"schemaVersion": 2', '"\\u0073chemaVersion": 2'));
  runBoth(dir, file, 2);
}));
