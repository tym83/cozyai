import { createHash } from 'node:crypto';
import { mkdir, writeFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { revision } from '../../../images/workbench-librechat/profile.mjs';
import { privateFile } from '../documentdb/config.mjs';
export const files = {
  'headers.ts': { path: 'packages/api/src/utils/headers.ts', sha256: '20cab99a9d0968df5d8140574d1b937cabbae7b484021bc1580f2705b1d195a7' },
  'env.ts': { path: 'packages/api/src/utils/env.ts', sha256: '2bb966bc7aeded8716ed70b57b24d2c18cf9434c384e34fbd7ecb4dbd58762ad' },
  'utils.ts': { path: 'packages/data-provider/src/utils.ts', sha256: '6044b74d4fba7f14bc65bb23d61182f56477d8bd32b6db9ae4e38051caf959e5' },
  'parsers.ts': { path: 'packages/data-provider/src/parsers.ts', sha256: '57f58e890034a6b67b2bed9686420b31ce58077e49b7a5c15a8dca993a51f902' },
  'mcp-headers.ts': { path: 'packages/api/src/mcp/headers.ts', sha256: 'f68b9547ab7fa1b7352bd6f1dd7c518c7adb4e3423d08f7e9c4e4dc034434162' },
  'agent-identity.ts': { path: 'packages/data-provider/src/agents/identity.ts', sha256: '6ce2d944fb68ebd40a492ff5c65410d5ea13c8c1256d2c634d93223e6bc4cd2d' },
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
