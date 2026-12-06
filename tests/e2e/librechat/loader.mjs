// The only substituted runtime dependency is the logging sink. Authentication,
// token decoding, expiry and substitution come from pinned upstream source.
import { registerHooks } from 'node:module';
const oidc = new URL('./upstream/oidc.ts', import.meta.url).href;
registerHooks({
  resolve(specifier, context, nextResolve) {
    if (context.parentURL === oidc && specifier === '@librechat/data-schemas') {
      return { url: new URL('./logger.mjs', import.meta.url).href, shortCircuit: true };
    }
    if (context.parentURL === oidc && specifier === '~/oauth/expiry') {
      return { url: new URL('./upstream/expiry.ts', import.meta.url).href, shortCircuit: true };
    }
    return nextResolve(specifier, context);
  },
});
