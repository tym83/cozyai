export const events = [];
export const logger = Object.fromEntries(['debug', 'info', 'warn', 'error'].map(level =>
  [level, (...args) => events.push({ level, args })]));
