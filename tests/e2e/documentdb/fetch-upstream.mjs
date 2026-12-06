import { createHash } from 'node:crypto';
import { mkdir, writeFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { privateFile } from './config.mjs';

export const revision = 'd4e85d2205c78413ee27d631d7e3b7313556f21d';
export const files = ['packages/data-schemas/src/schema/message.ts', 'packages/data-schemas/src/schema/fading.ts', 'LICENSE'];
const hashes = {
  'message.ts': 'f442a07fa5834aae0d8e7f7ea2d2fe29b7d2f3f9fc710e3954c4053ba13a57e1',
  'fading.ts': '908b8e3c650f0c47b966a693ec36c4264a204b3ee2fc6fdb52f27f1a1a0e0fec',
  LICENSE: '1ce5c9d51e5ab764b44142cd44d1e687f5bfe32f807c7221c14d061007309b97',
};

function verify(name, body) {
  if (createHash('sha256').update(body).digest('hex') !== hashes[name]) throw new Error('source digest mismatch');
}

export async function verifyUpstream(directory = new URL('./upstream/', import.meta.url)) {
  for (const name of Object.keys(hashes)) verify(name, await privateFile(new URL(name, directory), 65536));
}

// Only immutable, bounded source files; no package scripts or upstream executables.
export async function fetchUpstream(directory = new URL('./upstream/', import.meta.url)) {
  await mkdir(directory, { recursive: true });
  const receipts = {};
  for (const path of files) {
    const response = await fetch(`https://raw.githubusercontent.com/LibreChat-AI/LibreChat/${revision}/${path}`, {
      redirect: 'error', signal: AbortSignal.timeout(15000),
    });
    if (!response.ok) throw new Error('upstream source unavailable');
    const reader = response.body.getReader();
    const chunks = [];
    let size = 0;
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        size += value.length;
        if (size > 65536) throw new Error('oversized source');
        chunks.push(value);
      }
    } finally { await reader.cancel(); }
    const body = Buffer.concat(chunks);
    if (!body.length) throw new Error('empty source');
    const name = path.split('/').at(-1);
    verify(name, body);
    await writeFile(new URL(name, directory), body, { mode: 0o600 });
    receipts[name] = createHash('sha256').update(body).digest('hex');
  }
  await writeFile(new URL('receipt.json', directory), JSON.stringify({ revision, files: receipts }), { mode: 0o600 });
  return fileURLToPath(directory);
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  fetchUpstream().catch(() => { process.stderr.write('Pinned schema fetch failed\n'); process.exitCode = 1; });
}
