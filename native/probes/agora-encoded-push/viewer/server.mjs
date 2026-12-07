// Loopback viewer for the ADR-P0005 probe. Serves index.html with the repository's
// Agora Web SDK bundle, hands it the viewer token from TOKENS_FILE, and appends
// credential-free receiver stats to build/agora-native-spike/logs/.
import { appendFile, mkdir, readFile } from 'node:fs/promises';
import { createServer } from 'node:http';

const page = new URL('./index.html', import.meta.url);
const bundle = new URL('../../../../node_modules/agora-rtc-sdk-ng/AgoraRTC_N-production.js', import.meta.url);
const logDir = new URL('../../../../build/agora-native-spike/logs/', import.meta.url);
const logFile = new URL('viewer-stats.jsonl', logDir);
const secretFields = /token|certificate|secret|encSalt|encryptionKey|encryptionKdfSalt/i;

function respond(res, status, type, body) {
  res.writeHead(status, {
    'Content-Type': type,
    'Content-Length': Buffer.byteLength(body),
    'Cache-Control': 'no-store',
    'Referrer-Policy': 'no-referrer',
    'X-Content-Type-Options': 'nosniff',
  });
  res.end(body);
}

function json(res, status, data) {
  respond(res, status, 'application/json; charset=utf-8', JSON.stringify(data));
}

async function start() {
  const { TOKENS_FILE, AUDIENCE_LEVEL = '2', ENCRYPTION, PORT = '8799' } = process.env;
  if (!TOKENS_FILE) throw new Error('Set TOKENS_FILE to a tokens JSON file.');
  const audienceLevel = Number(AUDIENCE_LEVEL);
  if (audienceLevel !== 1 && audienceLevel !== 2) throw new Error('AUDIENCE_LEVEL must be 1 or 2.');
  const port = Number(PORT);
  if (!/^[0-9]+$/.test(PORT) || port > 65535) throw new Error('PORT must be a valid TCP port.');

  let tokens;
  try {
    tokens = JSON.parse(await readFile(TOKENS_FILE, 'utf8'));
  } catch {
    throw new Error('Could not read the tokens JSON file.');
  }
  const { appId, channel, viewerUid, viewerToken, publisherUid, publisherToken, encSecret, encSaltB64 } = tokens ?? {};
  const isText = (value) => typeof value === 'string' && value.length > 0;
  const isUid = (value) => Number.isInteger(value) && value > 0 && value <= 0xffffffff;
  if (![appId, channel, viewerToken].every(isText) || !isUid(viewerUid) || !isUid(publisherUid)) {
    throw new Error('Tokens JSON is missing required viewer settings.');
  }
  const config = { appId, channel, viewerUid, viewerToken, publisherUid, audienceLevel };
  if (ENCRYPTION !== 'off') {
    if (!isText(encSecret) || typeof encSaltB64 !== 'string' ||
        !/^[A-Za-z0-9+/]{43}=$/.test(encSaltB64) || Buffer.from(encSaltB64, 'base64').length !== 32) {
      throw new Error('Tokens JSON requires an encryption secret and a base64-encoded 32-byte salt.');
    }
    Object.assign(config, { encSecret, encSaltB64 });
  }
  const credentials = new Set([publisherToken, viewerToken, encSecret, encSaltB64].filter(isText));
  const [html, js] = await Promise.all([readFile(page), readFile(bundle)]);
  await mkdir(logDir, { recursive: true });
  let writes = Promise.resolve();

  const server = createServer(async (req, res) => {
    try {
      if (req.headers.host !== '127.0.0.1:' + server.address().port &&
          !(server.address().port === 80 && req.headers.host === '127.0.0.1')) {
        return json(res, 403, { error: 'Use the loopback URL printed at startup.' });
      }
      if (req.method === 'GET' && req.url === '/') return respond(res, 200, 'text/html; charset=utf-8', html);
      if (req.method === 'GET' && req.url === '/AgoraRTC_N-production.js') {
        return respond(res, 200, 'text/javascript; charset=utf-8', js);
      }
      if (req.method === 'GET' && req.url === '/config') return json(res, 200, config);
      if (req.method !== 'POST' || req.url !== '/stats') return json(res, 404, { error: 'Not found.' });
      if (req.headers['content-type']?.split(';')[0] !== 'application/json') {
        return json(res, 415, { error: 'Expected application/json.' });
      }
      const chunks = [];
      let bytes = 0;
      for await (const chunk of req) {
        bytes += chunk.length;
        if (bytes > 64 * 1024) return json(res, 413, { error: 'Stats event is too large.' });
        chunks.push(chunk);
      }
      let line;
      try {
        const event = JSON.parse(Buffer.concat(chunks).toString());
        if (!event || typeof event !== 'object' || Array.isArray(event)) throw new Error();
        line = JSON.stringify({ t: new Date().toISOString(), ...event }, (key, value) => {
          if (secretFields.test(key) || (typeof value === 'string' &&
              [...credentials].some((credential) => value.includes(credential)))) throw new Error();
          return value;
        });
      } catch {
        return json(res, 400, { error: 'Invalid stats object or credential field.' });
      }
      const write = writes.then(() => appendFile(logFile, line + '\n'));
      writes = write.catch(() => {});
      await write;
      return json(res, 200, { ok: true });
    } catch {
      if (!res.headersSent) json(res, 500, { error: 'Viewer request failed.' });
    }
  });
  server.once('error', () => {
    console.error('Could not listen on the requested loopback port.');
    process.exitCode = 1;
  });
  server.listen(port, '127.0.0.1', () => {
    console.log('Viewer listening on http://127.0.0.1:' + server.address().port);
  });
}

start().catch(() => {
  console.error('Viewer startup failed. Check TOKENS_FILE, ENCRYPTION, AUDIENCE_LEVEL, PORT, and the local SDK bundle.');
  process.exitCode = 1;
});
