import { registerHooks } from 'node:module';

// Preserve the pinned schema, state transitions and index retry code. Only the
// logging sink is replaced so errors cannot print fixture connection details.
export const events = [];
export default Object.fromEntries(['debug', 'info', 'warn', 'error'].map(level =>
  [level, (...args) => events.push({ level, args })]));
const methods = new URL('./upstream/refresh-methods.ts', import.meta.url).href;
const retry = new URL('./upstream/retry.ts', import.meta.url).href;
registerHooks({
  resolve(specifier, context, nextResolve) {
    if ([methods, retry].includes(context.parentURL) && specifier === '~/config/winston') {
      return { url: import.meta.url, shortCircuit: true };
    }
    if (context.parentURL === methods && specifier === '~/utils/retry') {
      return { url: retry, shortCircuit: true };
    }
    return nextResolve(specifier, context);
  },
});
