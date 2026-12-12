import assert from 'node:assert/strict';
import { createHash, generateKeyPairSync } from 'node:crypto';
import { createServer } from 'node:http';
import { spawnSync } from 'node:child_process';
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  statSync,
  writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test, { after } from 'node:test';
import { fileURLToPath } from 'node:url';
import { parseDeploymentOutput, promotionFailureKind } from '../deploy.mjs';
import { localAssets, verifyPublic } from '../publish-evidence.mjs';
import { readTar } from '../lib/tar.mjs';
import { runChecks } from '../lib/smoke.mjs';
import {
  NONCE_HEADER,
  SIGNATURE_HEADER,
  loadPublicKey,
  loadResponseSigner,
  verifyResponseSignature,
} from '../../signing.mjs';
import { startLocalServer } from '../serve-local.mjs';

const testDir = dirname(fileURLToPath(import.meta.url));
const deployDir = dirname(testDir);
const buildScript = join(deployDir, 'build.mjs');
const verifyScript = join(deployDir, 'verify-archive.mjs');
const claimFixture = join(testDir, 'fixtures', 'claim.json');
const handlerFixture = join(testDir, 'fixtures', 'handler', 'verify.mjs');
const tempRoot = mkdtempSync(join(tmpdir(), 'provenance-deploy-test-'));

after(() => rmSync(tempRoot, { recursive: true, force: true }));

function ephemeralSigner() {
  const { privateKey, publicKey } = generateKeyPairSync('ec', { namedCurve: 'P-384' });
  return {
    signingKey: privateKey.export({ type: 'pkcs8', format: 'der' }).toString('base64'),
    publicKeyPem: publicKey.export({ type: 'spki', format: 'pem' }),
  };
}

async function listen(server) {
  await new Promise((resolveListen, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolveListen);
  });
  return `http://127.0.0.1:${server.address().port}`;
}

async function readSignedJson(response, publicKeyPem) {
  const bytes = Buffer.from(await response.arrayBuffer());
  const signature = response.headers.get(SIGNATURE_HEADER);
  assert.ok(signature, `response is missing ${SIGNATURE_HEADER}`);
  assert.ok(
    verifyResponseSignature(loadPublicKey(publicKeyPem), bytes, signature),
    `${SIGNATURE_HEADER} does not match the exact response body`,
  );
  return JSON.parse(bytes.toString('utf8'));
}

function build(out, options = {}) {
  const env = {
    PATH: process.env.PATH,
    HOME: process.env.HOME,
    TMPDIR: process.env.TMPDIR,
    ...(options.env ?? {}),
  };
  return spawnSync(
    process.execPath,
    [
      buildScript,
      '--handler',
      options.handler ?? handlerFixture,
      '--claim',
      options.claim ?? claimFixture,
      '--out',
      out,
    ],
    { encoding: 'utf8', env },
  );
}

function mustBuild(out, options) {
  const result = build(out, options);
  assert.equal(result.status, 0, result.stderr);
  return JSON.parse(result.stdout);
}

test('build is deterministic and produces a verifiable archive', () => {
  const first = join(tempRoot, 'first');
  const second = join(tempRoot, 'second');
  const summary = mustBuild(first);
  mustBuild(second);
  assert.deepEqual(readFileSync(join(first, 'deployment.tar')),
    readFileSync(join(second, 'deployment.tar')));
  assert.equal(summary.archive_sha256,
    JSON.parse(readFileSync(join(first, 'build-summary.json'), 'utf8')).archive_sha256);

  const extracted = join(tempRoot, 'extracted');
  const verified = spawnSync(
    process.execPath,
    [
      verifyScript,
      '--archive',
      join(first, 'deployment.tar'),
      '--claim',
      join(first, 'deployment-claim.json'),
      '--extract',
      extracted,
    ],
    { encoding: 'utf8' },
  );
  assert.equal(verified.status, 0, verified.stderr);
  const checked = JSON.parse(verified.stdout);
  assert.equal(checked.archive_sha256, summary.archive_sha256);
  assert.equal(checked.code_sha256, summary.code_sha256);

  const entries = readTar(join(first, 'deployment.tar'));
  assert.ok(entries.every((entry) => entry.mtime === 0 && entry.uid === 0 && entry.gid === 0));
  const link = entries.find((entry) => entry.path.endsWith('/api/v1/deployment.func'));
  assert.equal(link.type, 'symlink');
  assert.equal(link.linkname, 'verify.func');
  assert.ok(!entries.some((entry) => entry.path.includes('/deploy/')));
  const paths = entries.map((entry) => entry.path);
  assert.ok(paths.some((path) => path.endsWith('/verify.func/signing.mjs')),
    'packaged function must include the signing module');
  assert.ok(!paths.some((path) => /\.(?:pem|key|p12|pfx)$/.test(path)),
    'packaged function must not include key material');
  assert.deepEqual(paths, [...paths].sort());
  assert.ok(statSync(join(first, 'deployment.tar')).size > 0);
});

test('build output does not depend on ambient deployment environment variables', () => {
  const clean = join(tempRoot, 'clean-env');
  const hostile = join(tempRoot, 'hostile-env');
  mustBuild(clean);
  mustBuild(hostile, {
    env: {
      VERCEL_TOKEN: 'should-not-leak',
      VERCEL_URL: 'attacker.example',
      VERCEL_DEPLOYMENT_ID: 'dpl_shouldnotleak',
      VERCEL_ENV: 'preview',
      PROVENANCE_CANONICAL_URL: 'https://attacker.example',
      PROVENANCE_RESPONSE_SIGNING_KEY: 'test-signing-key-must-not-leak',
      NODE_ENV: 'development',
    },
  });
  assert.deepEqual(readFileSync(join(clean, 'deployment.tar')),
    readFileSync(join(hostile, 'deployment.tar')));
  for (const entry of readTar(join(hostile, 'deployment.tar'))) {
    if (entry.data) {
      assert.ok(!entry.data.includes('test-signing-key-must-not-leak'),
        `ambient signing key leaked into ${entry.path}`);
      assert.ok(!entry.data.includes('PRIVATE KEY'), `private key material in ${entry.path}`);
    }
  }
});

test('packaged wrapper signs metadata and delegates verification', async () => {
  const out = join(tempRoot, 'server');
  const summary = mustBuild(out);
  const { signingKey, publicKeyPem } = ephemeralSigner();
  const local = await startLocalServer({ outputDir: out, signingKey });
  try {
    const response = await fetch(`${local.baseUrl}/api/v1/deployment`);
    assert.equal(response.status, 200);
    const meta = await readSignedJson(response, publicKeyPem);
    assert.equal(meta.schema, 1);
    assert.equal(meta.canonical_url, 'https://capsulad-provenance.vercel.app');
    assert.equal(meta.source.repository, 'example/capsulad');
    assert.equal(meta.build.code_sha256, summary.code_sha256);
    assert.equal(meta.deployment.observed_host, new URL(local.baseUrl).host);
    assert.equal(meta.trust.runtime_attestation, false);
    assert.ok(meta.trust.does_not_attest.length > 0);
    assert.ok(meta.evidence.archive_url.endsWith('/deployment.tar'));

    const head = await fetch(`${local.baseUrl}/api/v1/deployment`, { method: 'HEAD' });
    assert.equal(head.status, 200);
    assert.equal(await head.text(), '');

    const options = await fetch(`${local.baseUrl}/api/v1/deployment`, { method: 'OPTIONS' });
    assert.equal(options.status, 204);

    const wrongMethod = await fetch(`${local.baseUrl}/api/v1/deployment`, { method: 'POST' });
    assert.equal(wrongMethod.status, 405);
    assert.equal((await readSignedJson(wrongMethod, publicKeyPem)).status, 'method_not_allowed');

    const nonce = Buffer.alloc(32, 5).toString('base64url');
    const invalid = await fetch(`${local.baseUrl}/api/v1/verify`, {
      method: 'POST',
      body: '{}',
      headers: { 'content-type': 'application/json', [NONCE_HEADER]: nonce },
    });
    assert.equal(invalid.status, 400);
    const invalidBody = await readSignedJson(invalid, publicKeyPem);
    assert.equal(invalidBody.status, 'invalid_request');
    assert.equal(invalidBody.nonce, nonce);

    const delegated = await fetch(`${local.baseUrl}/api/v1/verify`, {
      method: 'POST',
      body: JSON.stringify({ kind: 'first_party_core', sha256: '0'.repeat(64) }),
      headers: { 'content-type': 'application/json' },
    });
    assert.equal(delegated.status, 200);
    assert.equal((await readSignedJson(delegated, publicKeyPem)).detail, 'fixture');
  } finally {
    await local.close();
  }
});

test('packaged wrapper fails closed on missing or malformed signing key', async () => {
  const out = join(tempRoot, 'server-bad-or-missing-key');
  mustBuild(out);
  const previous = process.env.PROVENANCE_RESPONSE_SIGNING_KEY;
  try {
    delete process.env.PROVENANCE_RESPONSE_SIGNING_KEY;
    const missing = await startLocalServer({ outputDir: out });
    try {
      for (const init of [
        undefined,
        {
          method: 'POST',
          body: JSON.stringify({ kind: 'first_party_core', sha256: '0'.repeat(64) }),
          headers: { 'content-type': 'application/json' },
        },
      ]) {
        const response = await fetch(`${missing.baseUrl}/api/v1/${init ? 'verify' : 'deployment'}`, init);
        assert.equal(response.status, 503);
        assert.equal(response.headers.get(SIGNATURE_HEADER), null);
        assert.equal((await response.json()).status, 'unavailable');
      }
    } finally {
      await missing.close();
    }

    process.env.PROVENANCE_RESPONSE_SIGNING_KEY = Buffer.from('not a p384 key').toString('base64');
    const malformed = await startLocalServer({ outputDir: out });
    try {
      const response = await fetch(`${malformed.baseUrl}/api/v1/deployment`);
      assert.equal(response.status, 503);
      assert.equal(response.headers.get(SIGNATURE_HEADER), null);
      const body = await response.json();
      assert.equal(body.status, 'unavailable');
      assert.equal(body.detail, 'response signing is misconfigured');
    } finally {
      await malformed.close();
    }
  } finally {
    if (previous === undefined) delete process.env.PROVENANCE_RESPONSE_SIGNING_KEY;
    else process.env.PROVENANCE_RESPONSE_SIGNING_KEY = previous;
  }
});

test('packaged wrapper signs from the production runtime key variable', async () => {
  const out = join(tempRoot, 'server-env-key');
  mustBuild(out);
  const { signingKey, publicKeyPem } = ephemeralSigner();
  const previous = process.env.PROVENANCE_RESPONSE_SIGNING_KEY;
  process.env.PROVENANCE_RESPONSE_SIGNING_KEY = signingKey;
  const local = await startLocalServer({ outputDir: out });
  try {
    const response = await fetch(`${local.baseUrl}/api/v1/deployment`);
    assert.equal(response.status, 200);
    const meta = await readSignedJson(response, publicKeyPem);
    assert.equal(meta.schema, 1);
    const nonce = Buffer.alloc(32, 11).toString('base64url');
    const verify = await fetch(`${local.baseUrl}/api/v1/verify`, {
      method: 'POST',
      body: JSON.stringify({ kind: 'first_party_core', sha256: '0'.repeat(64) }),
      headers: { 'content-type': 'application/json', [NONCE_HEADER]: nonce },
    });
    assert.equal(verify.status, 200);
    const body = await readSignedJson(verify, publicKeyPem);
    assert.equal(body.detail, 'fixture');
    assert.equal(body.nonce, nonce);
  } finally {
    if (previous === undefined) delete process.env.PROVENANCE_RESPONSE_SIGNING_KEY;
    else process.env.PROVENANCE_RESPONSE_SIGNING_KEY = previous;
    await local.close();
  }
});

test('smoke treats unsigned or tampered responses as unavailable', async () => {
  const expected = {
    commitSha: 'a'.repeat(40),
    codeSha256: 'b'.repeat(64),
    claimSha256: 'c'.repeat(64),
    canonicalUrl: 'https://example.com',
  };
  const { signingKey, publicKeyPem } = ephemeralSigner();
  const signer = loadResponseSigner(signingKey);
  const unsigned = createServer((req, res) => {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end('{"schema":1}');
  });
  const tampered = createServer((req, res) => {
    const bytes = Buffer.from('{"schema":1}', 'utf8');
    const signature = signer.sign(bytes);
    const flipped = `${signature[0] === 'A' ? 'B' : 'A'}${signature.slice(1)}`;
    res.writeHead(200, {
      'content-type': 'application/json',
      [SIGNATURE_HEADER]: flipped,
    });
    res.end(bytes);
  });
  try {
    const unsignedUrl = await listen(unsigned);
    await assert.rejects(
      runChecks({
        baseUrl: unsignedUrl,
        expected,
        live: false,
        retry: { attempts: 1, delayMs: 0 },
        publicKey: publicKeyPem,
      }),
      new RegExp(`missing ${SIGNATURE_HEADER}`),
    );
    const tamperedUrl = await listen(tampered);
    await assert.rejects(
      runChecks({
        baseUrl: tamperedUrl,
        expected,
        live: false,
        retry: { attempts: 1, delayMs: 0 },
        publicKey: publicKeyPem,
      }),
      /not valid for the exact response body/,
    );
  } finally {
    await new Promise((resolveClose) => unsigned.close(resolveClose));
    await new Promise((resolveClose) => tampered.close(resolveClose));
  }
});

test('smoke checks bind the exact claim and candidate deployment identity', async () => {
  const out = join(tempRoot, 'smoke-claim');
  mustBuild(out);
  const claimText = readFileSync(join(out, 'deployment-claim.json'), 'utf8');
  const claim = JSON.parse(claimText);
  const expected = {
    commitSha: claim.commit_sha,
    codeSha256: claim.code_sha256,
    claimSha256: createHash('sha256').update(claimText).digest('hex'),
    canonicalUrl: claim.canonical_url,
  };
  const { signingKey, publicKeyPem } = ephemeralSigner();
  const local = await startLocalServer({ outputDir: out, signingKey });
  const previous = {
    id: process.env.VERCEL_DEPLOYMENT_ID,
    url: process.env.VERCEL_URL,
  };
  const retry = { attempts: 1, delayMs: 0 };
  try {
    const accepted = await runChecks({
      baseUrl: local.baseUrl,
      expected,
      live: false,
      publicKey: publicKeyPem,
      retry,
    });
    assert.equal(accepted.metadata.build.claim_sha256, expected.claimSha256);

    await assert.rejects(
      runChecks({
        baseUrl: local.baseUrl,
        expected: { ...expected, claimSha256: '0'.repeat(64) },
        live: false,
        publicKey: publicKeyPem,
        retry,
      }),
      /deployment claim digest/,
    );

    process.env.VERCEL_DEPLOYMENT_ID = 'dpl_Candidate123';
    process.env.VERCEL_URL = new URL(local.baseUrl).host;
    const withIdentity = {
      ...expected,
      deploymentId: 'dpl_Candidate123',
      deploymentUrl: local.baseUrl,
    };
    await runChecks({
      baseUrl: local.baseUrl,
      expected: withIdentity,
      live: false,
      publicKey: publicKeyPem,
      retry,
    });
    await assert.rejects(
      runChecks({
        baseUrl: local.baseUrl,
        expected: { ...withIdentity, deploymentId: 'dpl_Other456' },
        live: false,
        publicKey: publicKeyPem,
        retry,
      }),
      /deployment id/,
    );
    await assert.rejects(
      runChecks({
        baseUrl: local.baseUrl,
        expected: { ...withIdentity, deploymentUrl: 'https://other.vercel.app' },
        live: false,
        publicKey: publicKeyPem,
        retry,
      }),
      /deployment host/,
    );
  } finally {
    if (previous.id === undefined) delete process.env.VERCEL_DEPLOYMENT_ID;
    else process.env.VERCEL_DEPLOYMENT_ID = previous.id;
    if (previous.url === undefined) delete process.env.VERCEL_URL;
    else process.env.VERCEL_URL = previous.url;
    await local.close();
  }
});

test('claim validation rejects unsafe or inconsistent input', () => {
  const base = JSON.parse(readFileSync(claimFixture, 'utf8'));
  const invalid = [
    { ...base, repository: '../escape' },
    { ...base, commit_sha: 'A'.repeat(40) },
    { ...base, canonical_url: 'https://capsulad-provenance.vercel.app/path' },
    { ...base, evidence: { ...base.evidence, archive_url: 'https://example.com/deployment.tar' } },
    { ...base, release_tag: 'provenance-deadbeef-run1-a1' },
    { ...base, token: 'ghp_abcdefghijklmnopqrstuvwxyz0123456789' },
    (() => {
      const clone = structuredClone(base);
      delete clone.workflow_run_url;
      return clone;
    })(),
  ];
  for (const [index, claim] of invalid.entries()) {
    const path = join(tempRoot, `invalid-claim-${index}.json`);
    writeFileSync(path, JSON.stringify(claim));
    const result = build(join(tempRoot, `invalid-out-${index}`), { claim: path });
    assert.notEqual(result.status, 0, `claim ${index} was accepted`);
  }
});

test('archive verification rejects tampering and missing files', () => {
  const out = join(tempRoot, 'tamper');
  mustBuild(out);
  const archive = join(out, 'deployment.tar');
  const copy = join(tempRoot, 'tampered.tar');
  copyFileSync(archive, copy);
  const bytes = readFileSync(copy);
  bytes[bytes.length - 600] ^= 0xff;
  writeFileSync(copy, bytes);
  const result = spawnSync(
    process.execPath,
    [verifyScript, '--archive', copy],
    { encoding: 'utf8' },
  );
  assert.notEqual(result.status, 0);
});

test('build fails cleanly without a handler or production lockfile', () => {
  const out = join(tempRoot, 'missing');
  const missing = build(out, { handler: join(tempRoot, 'absent.mjs') });
  assert.notEqual(missing.status, 0);
  assert.equal(existsSync(out), false);

  const source = join(tempRoot, 'dep-source');
  mkdirSync(source, { recursive: true });
  writeFileSync(join(source, 'verify.mjs'), readFileSync(handlerFixture));
  writeFileSync(
    join(source, 'package.json'),
    JSON.stringify({ type: 'module', dependencies: { 'left-pad': '1.3.0' } }),
  );
  const depOut = join(tempRoot, 'dep-out');
  const dep = build(depOut, { handler: join(source, 'verify.mjs') });
  assert.notEqual(dep.status, 0);
  assert.match(dep.stderr, /package-lock\.json/);
});

test('build removes a previous output when a replacement fails', () => {
  const out = join(tempRoot, 'replace');
  mustBuild(out);
  assert.ok(existsSync(join(out, 'deployment.tar')));
  const failed = build(out, { handler: join(tempRoot, 'absent-again.mjs') });
  assert.notEqual(failed.status, 0);
  assert.equal(existsSync(out), false);
});

test('deployment CLI JSON parsing accepts documented shapes', () => {
  assert.deepEqual(
    parseDeploymentOutput('{"status":"ok","deployment":{"id":"dpl_AbC123","url":"app-abc.vercel.app"}}'),
    { id: 'dpl_AbC123', url: 'https://app-abc.vercel.app' },
  );
  assert.deepEqual(
    parseDeploymentOutput('https://example.vercel.app\n{"url":"https://example.vercel.app"}'),
    { id: null, url: 'https://example.vercel.app' },
  );
  assert.throws(() => parseDeploymentOutput('not json'));
});

test('promotion failures distinguish ambiguous from safely failed outcomes', () => {
  const timeout = new Error('vercel promote failed\nError: request timed out');
  timeout.timeout = true;
  assert.equal(promotionFailureKind(timeout), 'ambiguous');
  assert.equal(
    promotionFailureKind(new Error('vercel promote failed\nError: socket hang up')),
    'ambiguous',
  );
  assert.equal(
    promotionFailureKind(new Error('vercel promote failed\nError: unexpected response')),
    'ambiguous',
  );
  assert.equal(
    promotionFailureKind(new Error('vercel promote failed\nError: Deployment not found')),
    'failed',
  );
});

test('evidence receipt links archive, deployment and production response', () => {
  const out = join(tempRoot, 'evidence');
  const summary = mustBuild(out);
  const claimText = readFileSync(join(out, 'deployment-claim.json'), 'utf8');
  const claim = JSON.parse(claimText);
  const claimSha256 = createHash('sha256').update(claimText).digest('hex');
  const metadata = (base) => ({
    schema: 1,
    service: 'capsulad-provenance',
    canonical_url: claim.canonical_url,
    source: { repository: claim.repository, commit_sha: claim.commit_sha },
    build: { code_sha256: claim.code_sha256, claim_sha256: claimSha256 },
    deployment: { observed_host: new URL(base).host },
  });
  const smoke = (base) => ({
    base_url: base,
    metadata: metadata(base),
    checks: [{ name: 'fixture', ok: true, detail: {} }],
    responses: {
      metadata: { status: 200, body: metadata(base) },
      invalid: { status: 400, body: { status: 'invalid_request' } },
      positive: { status: 200, body: { status: 'verified' } },
      negative: { status: 200, body: { status: 'not_found' } },
    },
  });
  const immutable = 'https://app-abc.vercel.app';
  const record = {
    schema: 1,
    deployment: {
      id: 'dpl_AbC123',
      url: immutable,
      immutable_url: immutable,
      canonical_url: claim.canonical_url,
      environment: 'production',
      promoted: true,
    },
    claim,
    smoke: { pre_promotion: smoke(immutable), post_promotion: smoke(claim.canonical_url) },
    observed_at_unix_ms: 1700000000000,
  };
  writeFileSync(join(out, 'deployment-record.json'), JSON.stringify(record));
  const evidenceDir = join(out, 'evidence');
  const result = spawnSync(
    process.execPath,
    [join(deployDir, 'evidence.mjs'), '--dist', out, '--out', evidenceDir],
    { encoding: 'utf8' },
  );
  assert.equal(result.status, 0, result.stderr);
  const receipt = JSON.parse(readFileSync(join(evidenceDir, 'receipt.json'), 'utf8'));
  assert.equal(receipt.subject.sha256, summary.archive_sha256);
  assert.equal(receipt.deployment.id, 'dpl_AbC123');
  assert.equal(receipt.deployment.canonical_url, claim.canonical_url);
  assert.equal(receipt.observations.post_promotion.metadata.source.commit_sha, claim.commit_sha);
  assert.equal(receipt.scope.runtime_attestation, false);
  assert.match(readFileSync(join(evidenceDir, 'release.md'), 'utf8'), /dpl_AbC123/);
  const sums = readFileSync(join(evidenceDir, 'SHA256SUMS'), 'utf8').trim().split('\n');
  assert.deepEqual(sums.map((line) => line.split('  ')[1]), [...sums.map((line) => line.split('  ')[1])].sort());
  for (const line of sums) {
    const [hash, name] = line.split('  ');
    const actual = readFileSync(join(evidenceDir, name));
    assert.equal(hash, createHash('sha256').update(actual).digest('hex'), name);
    assert.ok(actual.length > 0);
  }
});

test('public evidence verification treats SHA256SUMS as the manifest', async () => {
  const digest = (data) => createHash('sha256').update(data).digest('hex');
  const makeEvidence = (name, mutateSums = (text) => text) => {
    const dir = join(tempRoot, name);
    mkdirSync(dir, { recursive: true });
    const files = {
      'deployment.tar': Buffer.from('archive bytes\n'),
      'deployment-claim.json': Buffer.from('{"schema":1}\n'),
      'deployment.sha256': Buffer.from(`${'a'.repeat(64)}  deployment.tar\n`),
      'code.sha256': Buffer.from(`${'b'.repeat(64)}  code_sha256\n`),
      'build-summary.json': Buffer.from('{"schema":1}\n'),
      'receipt.json': Buffer.from('{"schema":1}\n'),
      'release.md': Buffer.from('# release\n'),
    };
    for (const [file, data] of Object.entries(files)) {
      writeFileSync(join(dir, file), data);
    }
    const sums = `${Object.keys(files)
      .sort()
      .map((file) => `${digest(files[file])}  ${file}`)
      .join('\n')}\n`;
    writeFileSync(join(dir, 'SHA256SUMS'), mutateSums(sums));
    writeFileSync(join(dir, 'receipt.sha256'), `${digest(files['receipt.json'])}  receipt.json\n`);
    return { dir, files };
  };
  const reader = (dir) => async (url) =>
    readFileSync(join(dir, new URL(url).pathname.split('/').pop()));
  const options = { repo: 'example/capsulad', tag: `provenance-${'c'.repeat(40)}-run1-a1` };

  const valid = makeEvidence('publish-valid');
  const result = await verifyPublic(options, localAssets(valid.dir), {
    download: reader(valid.dir),
  });
  assert.equal(result.archive_sha256, digest(valid.files['deployment.tar']));
  assert.ok(result.assets.includes('SHA256SUMS'));

  await assert.rejects(
    verifyPublic(options, localAssets(valid.dir), {
      download: async (url) => {
        const name = new URL(url).pathname.split('/').pop();
        return name === 'SHA256SUMS'
          ? Buffer.from(`${readFileSync(join(valid.dir, name), 'utf8')}\n`)
          : readFileSync(join(valid.dir, name));
      },
    }),
    /public SHA256SUMS differs from local bytes/,
  );

  const wrong = makeEvidence('publish-wrong-entry', (text) =>
    text.replace(/^[0-9a-f]{64}  release\.md$/m, `${'0'.repeat(64)}  release.md`));
  await assert.rejects(
    verifyPublic(options, localAssets(wrong.dir), {
      download: reader(wrong.dir),
    }),
    /SHA256SUMS mismatch for release\.md/,
  );
});

test('claim-from-env derives only declared build inputs', () => {
  const out = join(tempRoot, 'claim-from-env.json');
  const env = {
    PATH: process.env.PATH,
    HOME: process.env.HOME,
    PROVENANCE_REPOSITORY: 'example/capsulad',
    PROVENANCE_REPOSITORY_ID: '123456',
    PROVENANCE_COMMIT_SHA: 'b'.repeat(40),
    PROVENANCE_COMMIT_REF: 'refs/heads/master',
    PROVENANCE_COMMIT_TIME: '1700000000',
    PROVENANCE_WORKFLOW: '.github/workflows/provenance-deploy.yml',
    PROVENANCE_RUN_ID: '99',
    PROVENANCE_RUN_ATTEMPT: '2',
    PROVENANCE_CANONICAL_URL: 'https://capsulad-provenance.vercel.app',
    PROVENANCE_RELEASE_TAG: `provenance-${'b'.repeat(40)}-run99-a2`,
  };
  const result = spawnSync(
    process.execPath,
    [join(deployDir, 'claim-from-env.mjs'), '--out', out],
    { encoding: 'utf8', env },
  );
  assert.equal(result.status, 0, result.stderr);
  const claim = JSON.parse(readFileSync(out, 'utf8'));
  assert.equal(claim.commit_sha, 'b'.repeat(40));
  assert.equal(claim.workflow_run_attempt, '2');
  assert.equal(claim.code_sha256, '0'.repeat(64));
  assert.equal(claim.toolchain.vercel_cli, '68.6.0');
});

test('repository contains no generated deployment artifacts', () => {
  const ignored = readdirSync(deployDir);
  assert.ok(!ignored.includes('dist'));
  const status = spawnSync('git', ['status', '--porcelain', '--', 'provenance/deploy'], {
    cwd: resolve(deployDir, '..', '..'),
    encoding: 'utf8',
  });
  assert.doesNotMatch(status.stdout, /node_modules|dist\//);
});
