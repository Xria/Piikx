import { createHmac, randomBytes } from 'node:crypto';
import { mkdir, realpath, writeFile } from 'node:fs/promises';
import { dirname, isAbsolute, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';
import { deflateSync, inflateSync } from 'node:zlib';

// Mints one-off ADR-P0005 probe tokens and encryption parameters into the ignored
// build/agora-native-spike work directory. The RTC-only AccessToken2 layout
// follows internal/server/agora/token.go and the AgoraIO/Tools reference
// (MIT, licenses/agora-tools-MIT.txt). The self-test compares inflated payloads
// because Go and Node can frame the same bytes differently in zlib.
const workDir = new URL('../../../../build/agora-native-spike/', import.meta.url);
function u16(value) {
  const out = Buffer.alloc(2);
  out.writeUInt16LE(value);
  return out;
}

function u32(value) {
  const out = Buffer.alloc(4);
  out.writeUInt32LE(value);
  return out;
}

function wireString(value) {
  const bytes = Buffer.from(value);
  return Buffer.concat([u16(bytes.length), bytes]);
}

function sign(key, value) {
  return createHmac('sha256', key).update(value).digest();
}

function token({ appId, certificate, channel, uid, publisher, issuedAt, salt, lifetime }) {
  if (![appId, certificate].every((value) => /^[\da-fA-F]{32}$/.test(value ?? ''))) {
    throw new Error('Set AGORA_APP_ID and AGORA_APP_CERTIFICATE to their 32-hex-character values.');
  }
  const privileges = publisher ? [1, 2, 3, 4] : [1];
  const body = Buffer.concat([
    wireString(appId), u32(issuedAt), u32(lifetime), u32(salt),
    u16(1), u16(1), u16(privileges.length),
    ...privileges.flatMap((privilege) => [u16(privilege), u32(lifetime)]),
    wireString(channel), wireString(uid === 0 ? '' : String(uid)),
  ]);
  const key = sign(u32(salt), sign(u32(issuedAt), certificate));
  const content = Buffer.concat([wireString(sign(key, body)), body]);
  return '007' + deflateSync(content).toString('base64');
}

function selfTest() {
  const vector = {
    appId: '970CA35de60c44645bbae8a215061b33',
    certificate: '5CFd2fd1755d40ecb72977518be15d3b',
    channel: '7d72365eb983485397e3e3f9d460bdda',
    uid: 2882341273, issuedAt: 1111111, salt: 1, lifetime: 600, publisher: false,
  };
  const expected = '007eJxSYBBbsMMnKq7p9Hf/HcIX5kce9b518kCiQgSr5Zrp4X1Tu6UUGCzNDZwdjU1TUs0Mkk1MzExMk5ISUy0SjQxNDcwMk4yN3b8IMEQwMTAwMoAwBIL4CgzmKeZGxmamqUmWFsYmFqbGluapxqnGaZYpJmYGSSkpiVwMRhYWRsYmhkbmxoAAAAD//8JqJOM=';
  const payload = (value) => inflateSync(Buffer.from(value.slice(3), 'base64'));
  const actual = token(vector);
  if (!actual.startsWith('007') || !payload(actual).equals(payload(expected))) {
    throw new Error('Audience token does not match the reference signed payload.');
  }
  const publisher = payload(token({ ...vector, publisher: true }));
  const countOffset = 34 + 2 + 32 + 12 + 4;
  if (publisher.readUInt16LE(countOffset) !== 4 || ![1, 2, 3, 4].every((id, index) => {
    const offset = countOffset + 2 + index * 6;
    return publisher.readUInt16LE(offset) === id && publisher.readUInt32LE(offset + 2) === 600;
  })) {
    throw new Error('Publisher token has incorrect RTC privileges.');
  }
  try {
    token({ ...vector, appId: 'short' });
  } catch {
    console.log('AccessToken2 self-test passed (reference payload, publisher privileges, malformed App ID).');
    return;
  }
  throw new Error('Malformed App ID was accepted.');
}

function positiveUint32(value, flag) {
  const number = Number(value);
  if (!/^[0-9]+$/.test(value ?? '') || number < 1 || number > 0xffffffff) {
    throw new Error(`${flag} must be a nonzero uint32.`);
  }
  return number;
}

async function main() {
  let values;
  try {
    ({ values } = parseArgs({ options: {
      'self-test': { type: 'boolean' },
      channel: { type: 'string' },
      'publisher-uid': { type: 'string' },
      'viewer-uid': { type: 'string' },
      'lifetime-sec': { type: 'string', default: '3600' },
      out: { type: 'string' },
    } }));
  } catch {
    throw new Error('Invalid arguments.');
  }
  if (values['self-test']) {
    selfTest();
    return;
  }
  const { channel, out } = values;
  if (!channel || channel.includes('\0') || Buffer.byteLength(channel) >= 64 || !out) {
    throw new Error('Supply --channel (1–63 UTF-8 bytes) and --out.');
  }
  const publisherUid = positiveUint32(values['publisher-uid'], '--publisher-uid');
  const viewerUid = positiveUint32(values['viewer-uid'], '--viewer-uid');
  const lifetime = positiveUint32(values['lifetime-sec'], '--lifetime-sec');
  if (publisherUid === viewerUid) throw new Error('Publisher and viewer UIDs must differ.');
  const appId = process.env.AGORA_APP_ID;
  const request = {
    appId, certificate: process.env.AGORA_APP_CERTIFICATE, channel, lifetime,
    issuedAt: Math.floor(Date.now() / 1000),
  };
  const salt = () => randomBytes(4).readUInt32LE();
  const result = {
    appId, channel, publisherUid, viewerUid,
    publisherToken: token({ ...request, uid: publisherUid, publisher: true, salt: salt() }),
    viewerToken: token({ ...request, uid: viewerUid, publisher: false, salt: salt() }),
    encSecret: randomBytes(24).toString('hex'),
    encSaltB64: randomBytes(32).toString('base64'),
  };
  await mkdir(workDir, { recursive: true });
  const root = await realpath(fileURLToPath(workDir));
  const target = resolve(out);
  const parent = relative(root, await realpath(dirname(target)));
  if (isAbsolute(parent) || parent === '..' || parent.startsWith('..\\') || parent.startsWith('../')) {
    throw new Error('--out must be inside build/agora-native-spike.');
  }
  // A fresh file avoids following an existing symlink or overwriting credentials.
  try {
    await writeFile(target, JSON.stringify(result, null, 2) + '\n', {
      flag: 'wx', mode: 0o600,
    });
  } catch {
    throw new Error('Could not create the token file. Use a new filename in an existing directory.');
  }
  console.log(`written to ${target}`);
}

main().catch((error) => {
  console.error(error.message);
  process.exitCode = 1;
});
