// Token decoding, expiry and header resolution use pinned upstream source.
// Only the logging sink is substituted; the provider barrel exposes original
// helper exports without loading unrelated schema/UI packages.
import { registerHooks } from 'node:module';
import { readFileSync } from 'node:fs';
const oidc = new URL('./upstream/oidc.ts', import.meta.url).href;
const source = name => new URL(`./upstream/${name}.ts`, import.meta.url).href;
const parsers = source('parsers');
registerHooks({
  resolve(specifier, context, nextResolve) {
    if ([oidc, source('env')].includes(context.parentURL) && specifier === '@librechat/data-schemas') {
      return { url: new URL('./logger.mjs', import.meta.url).href, shortCircuit: true };
    }
    if (context.parentURL === oidc && specifier === '~/oauth/expiry') {
      return { url: new URL('./upstream/expiry.ts', import.meta.url).href, shortCircuit: true };
    }
    const mappings = {
      [source('headers')]: { './env': source('env') },
      [source('env')]: { './oidc': oidc, '~/mcp/headers': source('mcp-headers'),
        'librechat-data-provider': new URL('./provider.mjs', import.meta.url).href },
    };
    const url = mappings[context.parentURL]?.[specifier];
    if (url) return { url, shortCircuit: true };
    return nextResolve(specifier, context);
  },
  load(url, context, nextLoad) {
    if (url !== parsers) return nextLoad(url, context);
    // The full pinned parser module has unrelated UI/schema dependencies. Retain
    // the complete dependency-free function used here, without reimplementing it.
    const body = readFileSync(new URL(url), 'utf8');
    const matches = [...body.matchAll(/^export function isEphemeralAgentId\(agentId: string \| null \| undefined\): boolean \{\n  return !agentId\?\.startsWith\('agent_'\);\n\}/gm)];
    if (matches.length !== 1) throw new Error('pinned parser export changed');
    return { format: 'module-typescript', source: matches[0][0], shortCircuit: true };
  },
});
