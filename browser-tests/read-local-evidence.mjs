import { closeSync, constants, fstatSync, lstatSync, openSync, readSync } from 'node:fs';
import { createHash } from 'node:crypto';
import { TextDecoder } from 'node:util';

const MAX_RECORD_BYTES = 65536;

// The operator chooses a private, stable local directory. Refuse links and
// nonregular files; read no more than the fixed byte limit, even if a file grows.
export function readBoundedRegularFile(path, limit) {
  let fd;
  try {
    if (typeof constants.O_NOFOLLOW !== 'number' || typeof constants.O_NONBLOCK !== 'number') throw new Error('Local evidence file rejected');
    const entry = lstatSync(path);
    if (!entry.isFile() || entry.nlink !== 1 || entry.size < 1 || entry.size > limit) throw new Error('Local evidence file rejected');
    fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    const before = fstatSync(fd);
    if (!before.isFile() || before.nlink !== 1 || before.dev !== entry.dev ||
        before.ino !== entry.ino || before.size !== entry.size) throw new Error('Local evidence file rejected');
    const chunks = [];
    const buffer = Buffer.alloc(65536);
    let count = 0;
    for (;;) {
      const read = readSync(fd, buffer, 0, buffer.length, null);
      if (read === 0) break;
      count += read;
      if (count > limit) throw new Error('Local evidence file rejected');
      chunks.push(Buffer.from(buffer.subarray(0, read)));
    }
    const after = fstatSync(fd);
    if (count !== before.size || after.size !== before.size || after.nlink !== 1 ||
        after.mtimeMs !== before.mtimeMs || after.ctimeMs !== before.ctimeMs) throw new Error('Local evidence file rejected');
    return Buffer.concat(chunks, count);
  } catch {
    throw new Error('Local evidence file rejected');
  } finally {
    if (fd !== undefined) closeSync(fd);
  }
}

// Both CLI entry points use the same bounded parser. Reject malformed UTF-8
// rather than silently replacing invalid bytes before applying the schema.
export function readEvidenceRecordSnapshot(path) {
  const bytes = readBoundedRegularFile(path, MAX_RECORD_BYTES);
  const record = JSON.parse(new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(bytes));
  return { record, recordSha256: createHash('sha256').update(bytes).digest('hex') };
}
