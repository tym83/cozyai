import { constants } from 'node:fs';
import { open } from 'node:fs/promises';

export async function privateFile(path, limit) {
  const file = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const stat = await file.stat();
    if (!stat.isFile() || (stat.mode & 0o077) || stat.size < 1 || stat.size > limit) {
      throw new Error('private bounded regular file required');
    }
    const buffer = Buffer.alloc(limit + 1);
    const { bytesRead } = await file.read(buffer, 0, buffer.length, 0);
    if (!bytesRead || bytesRead > limit) throw new Error('invalid file size');
    return buffer.subarray(0, bytesRead).toString('utf8');
  } finally {
    await file.close();
  }
}

export function validate(config) {
  const fields = ['database', 'endpoint', 'usernameFile', 'passwordFile', 'caFile'];
  if (!config || Array.isArray(config) || Object.keys(config).length !== fields.length ||
      fields.some(key => typeof config[key] !== 'string' || !config[key] || config[key].length > 2048)) {
    throw new Error('invalid fixture configuration');
  }
  if (!/^workbench-e2e-[a-z0-9-]{1,40}$/.test(config.database)) throw new Error('dedicated fixture required');
  const url = new URL(config.endpoint);
  if (url.protocol !== 'mongodb:' || !url.hostname || !url.port || url.username || url.password ||
      !['', '/'].includes(url.pathname) || url.search || url.hash) {
    throw new Error('single explicit Mongo origin required');
  }
  return config;
}

export async function connectionOptions(config) {
  validate(config);
  const user = (await privateFile(config.usernameFile, 256)).trim();
  const pass = (await privateFile(config.passwordFile, 8192)).trim();
  if (!user || !pass || /[\x00-\x20\x7f]/.test(user + pass)) throw new Error('invalid fixture credential');
  return {
    dbName: config.database, user, pass, authSource: 'admin', authMechanism: 'SCRAM-SHA-256',
    tls: true, tlsCAFile: config.caFile, tlsAllowInvalidCertificates: false, tlsAllowInvalidHostnames: false,
    directConnection: true, retryWrites: false, retryReads: false, maxPoolSize: 3,
    serverSelectionTimeoutMS: 5000, connectTimeoutMS: 3000, socketTimeoutMS: 10000,
    autoIndex: false, autoCreate: false,
  };
}
