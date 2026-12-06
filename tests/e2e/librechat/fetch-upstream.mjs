import { createHash } from 'node:crypto';
import { mkdir, writeFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { revision } from '../../../images/workbench-librechat/profile.mjs';
import { privateFile } from '../documentdb/config.mjs';
export const files = {
  'oidc.ts': { path: 'packages/api/src/utils/oidc.ts', sha256: '1edbe772fe50949cb2f848fa43cc46f7f94ff50395c19478955b546ee3b99d2e' },
  'expiry.ts': { path: 'packages/api/src/oauth/expiry.ts', sha256: 'b818fcc976a6078aaaedebe19fc204daf3c4febf16c96c6b7215de84a3424de1' },
  LICENSE: { path: 'LICENSE', sha256: '1ce5c9d51e5ab764b44142cd44d1e687f5bfe32f807c7221c14d061007309b97' },
};
const directory = new URL('./upstream/', import.meta.url);
const digest = body => createHash('sha256').update(body).digest('hex');
export async function verifyUpstream(root = directory) {
  for (const [name, entry] of Object.entries(files)) {
    const body = await privateFile(new URL(name, root), 65536);
    if (body.length > 65536 || digest(body) !== entry.sha256) throw new Error('upstream source mismatch');
  }
}
export async function fetchUpstream() {
  await mkdir(directory, { recursive: true });
  for (const [name, entry] of Object.entries(files)) {
    const response = await fetch(`https://raw.githubusercontent.com/LibreChat-AI/LibreChat/${revision}/${entry.path}`,
      { redirect: 'error', signal: AbortSignal.timeout(15000) });
    if (!response.ok) throw new Error('upstream unavailable');
    const chunks = [];
    let size = 0;
    for await (const chunk of response.body) {
      size += chunk.length;
      if (size > 65536) throw new Error('source too large');
      chunks.push(chunk);
    }
    const body = Buffer.concat(chunks);
    if (digest(body) !== entry.sha256) throw new Error('upstream source mismatch');
    await writeFile(new URL(name, directory), body, { mode: 0o600 });
  }
}
if (process.argv[1] === fileURLToPath(import.meta.url)) {
  fetchUpstream().catch(() => { console.error('Pinned LibreChat source fetch failed'); process.exitCode = 1; });
}
