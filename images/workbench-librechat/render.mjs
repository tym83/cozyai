#!/usr/bin/env node
import { buildProfile } from './profile.mjs';
try {
  if (process.argv.length !== 2) throw new Error('stdin only');
  const chunks = [];
  let size = 0;
  for await (const chunk of process.stdin) {
    size += chunk.length;
    if (size > 32768) throw new Error('input too large');
    chunks.push(chunk);
  }
  const profile = buildProfile(JSON.parse(Buffer.concat(chunks).toString('utf8')));
  process.stdout.write(`${JSON.stringify(profile, null, 2)}\n`);
} catch {
  process.stderr.write('Invalid workbench LibreChat profile\n');
  process.exitCode = 1;
}
