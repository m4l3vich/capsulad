import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { PassThrough } from 'node:stream';
import test from 'node:test';
import { bundleFromJSON } from '@sigstore/bundle';
import { NONCE_HEADER } from '../signing.mjs';
import { X509Certificate } from '@sigstore/core';
import { TrustedRoot } from '@sigstore/protobuf-specs';
import { toTrustMaterial, toSignedEntity, Verifier } from '@sigstore/verify';

import {
  createHandler,
  isGithubPrivateIssuer,
  parseWorkflowUri,
  sameWorkflowUri,
  verifyCertificateIdentity,
  KIND_FIRST_PARTY_APP,
  KIND_FIRST_PARTY_CORE,
  KIND_GITHUB_ATTESTATION,
  STATUS_NOT_FOUND,
  STATUS_UNAVAILABLE,
  STATUS_VERIFICATION_FAILED,
  STATUS_VERIFIED,
  VERIFY_PATH,
} from '../verify.mjs';

const FIXED_NOW = 1_790_000_000_000;
const APPS_DIGEST = 'b86a59f42d10d6fdb7d744e30ebc08e68259b61b5aa62bf716bc183eef1e390a';
const CORE_DIGEST = '4d07b6b852a8b474fd4b4b36f0332f1e9df50c10e19dd8c80e8230ad080ee37c';
const APPS_COMMIT = '0293bd444c37229650cde3c028c102afae9330d1';
const ZERO_DIGEST = '0'.repeat(64);

function fixture(name) {
  return new URL(`../fixtures/${name}`, import.meta.url);
}

function readJson(name) {
  return JSON.parse(readFileSync(fixture(name), 'utf8'));
}

const appsBundle = readJson('apps-bundle.json');
const coreBundle = readJson('core-bundle.json');
const trustMaterial = toTrustMaterial(
  TrustedRoot.fromJSON(readJson('trusted_root_public_good.json')),
);
const privateTrustMaterial = toTrustMaterial(
  TrustedRoot.fromJSON(readJson('trusted_root_github.json')),
);
const privateBundle = JSON.parse(
  readFileSync(fixture('github-private-bundle.jsonl'), 'utf8').trim(),
);
const PRIVATE_DIGEST = 'ae57936def59bc4c75edd3a837d89bcefc6d3a5e31d55a6fa7a71624f92c3c3b';
const PRIVATE_COMMIT = 'a6c23b9806c593664f68637c8f9d45dfcf98b2db';
const reusableBundle = readJson('reusable-workflow-bundle.json');
const REUSABLE_DIGEST = '49a3aa6075e0f49f82843e74b5baa614ad2a588e6675612bf108a0a008c5ac25';
const REUSABLE_COMMIT = '95baf27389e83e6a5c48f42e190d48d7abcea19e';

function makeReq(body, options = {}) {
  const req = new PassThrough();
  req.method = options.method ?? 'POST';
  req.url = options.url ?? VERIFY_PATH;
  req.headers = options.headers ?? {};
  if (options.stream) {
    req.end(typeof body === 'string' ? body : JSON.stringify(body));
  } else if (body !== undefined) {
    req.body = body;
  }
  return req;
}

function makeRes() {
  return {
    statusCode: 0,
    headers: {},
    body: undefined,
    writableEnded: false,
    destroyed: false,
    setHeader(name, value) {
      this.headers[name.toLowerCase()] = String(value);
    },
    end(chunk) {
      this.body = chunk === undefined ? '' : Buffer.from(chunk).toString('utf8');
      this.writableEnded = true;
    },
    on() {},
    once() {},
    removeListener() {},
  };
}

async function call(handler, body, options) {
  const req = makeReq(body, options);
  const res = makeRes();
  await handler(req, res);
  return {
    status: res.statusCode,
    headers: res.headers,
    json: res.body === undefined ? undefined : JSON.parse(res.body),
    raw: res.body,
  };
}

function handlerWith(overrides = {}) {
  return createHandler({
    getTrustMaterial: async () => trustMaterial,
    getPrivateTrustMaterial: async () => privateTrustMaterial,
    now: () => FIXED_NOW,
    fetchImpl: async () => {
      throw new Error('network disabled in tests');
    },
    ...overrides,
  });
}

function signedIdentity(bundle) {
  return new Verifier(trustMaterial).verify(toSignedEntity(bundleFromJSON(bundle))).identity;
}

function firstPartyPredicate(bundle) {
  const statement = JSON.parse(
    Buffer.from(bundle.dsseEnvelope.payload, 'base64').toString('utf8'),
  );
  const buildDefinition = statement.predicate.buildDefinition;
  const workflow = buildDefinition.externalParameters.workflow;
  const github = buildDefinition.internalParameters.github;
  const dependency = buildDefinition.resolvedDependencies.find(
    (candidate) => typeof candidate.uri === 'string' && candidate.uri.includes('@refs/tags/'),
  );
  return {
    workflow: { path: workflow.path, ref: workflow.ref, repository: 'm4l3vich/capsulad' },
    github: {
      repositoryId: github.repository_id,
      repositoryOwnerId: github.repository_owner_id,
      eventName: github.event_name,
      invocationId: statement.predicate.runDetails.metadata.invocationId,
    },
    commitSha: dependency.digest.gitCommit,
  };
}

function withOid(identity, oid, value) {
  return {
    ...identity,
    oids: identity.oids.map((entry) =>
      entry.oid.id.join('.') === oid ? { ...entry, value: Buffer.from(value, 'utf8') } : entry,
    ),
  };
}

function apiResponse(bundles, { status = 200, headers = {} } = {}) {
  return new Response(
    JSON.stringify({
      attestations: bundles.map((bundle) => ({
        repository_id: 999,
        bundle_url: 'https://attacker.invalid/bundle.json',
        bundle,
      })),
    }),
    { status, headers: { 'content-type': 'application/json', ...headers } },
  );
}

function successfulLookup(bundles) {
  const calls = [];
  return {
    calls,
    fetchImpl: async (url, init) => {
      calls.push({ url, init });
      return apiResponse(bundles);
    },
  };
}

function githubRequest(overrides = {}) {
  return {
    kind: KIND_GITHUB_ATTESTATION,
    sha256: APPS_DIGEST,
    repository: 'm4l3vich/capsulad',
    workflow: '.github/workflows/release-apps.yml',
    bundle: JSON.stringify(appsBundle),
    ...overrides,
  };
}

function tamperPayload(bundle) {
  const copy = structuredClone(bundle);
  const payload = JSON.parse(
    Buffer.from(copy.dsseEnvelope.payload, 'base64').toString('utf8'),
  );
  payload.subject[0].name = 'gnu__forged.tar.gz';
  copy.dsseEnvelope.payload = Buffer.from(JSON.stringify(payload), 'utf8').toString('base64');
  return copy;
}

function tamperSignature(bundle) {
  const copy = structuredClone(bundle);
  const signature = copy.dsseEnvelope.signatures[0].sig;
  const first = signature[0] === 'A' ? 'B' : 'A';
  copy.dsseEnvelope.signatures[0].sig = first + signature.slice(1);
  return copy;
}

test('real signed first-party app bundle verifies by github_attestation', async () => {
  const { status, json } = await call(handlerWith(), githubRequest());

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.sha256, APPS_DIGEST);
  assert.equal(json.repository, 'm4l3vich/capsulad');
  assert.equal(json.repository_id, '1454367395');
  assert.equal(json.workflow, '.github/workflows/release-apps.yml');
  assert.equal(json.workflow_ref, 'refs/tags/apps-20261123');
  assert.equal(json.commit_sha, APPS_COMMIT);
  assert.equal(json.verified_at_unix_ms, FIXED_NOW);
  assert.equal(json.trusted_root_current, true);
});

test('real signed core release bundle verifies by github_attestation', async () => {
  const { status, json } = await call(
    handlerWith(),
    githubRequest({
      sha256: CORE_DIGEST,
      workflow: '.github/workflows/release-core.yml',
      bundle: JSON.stringify(coreBundle),
    }),
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.repository_id, '1454367395');
  assert.equal(json.workflow, '.github/workflows/release-core.yml');
  assert.equal(json.commit_sha, APPS_COMMIT);
});

test('first_party_app looks up the official repository and ignores API metadata', async () => {
  const lookup = successfulLookup([appsBundle]);
  const handler = handlerWith({ fetchImpl: lookup.fetchImpl });

  const { status, json } = await call(handler, {
    kind: KIND_FIRST_PARTY_APP,
    sha256: APPS_DIGEST,
  });

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.repository, 'm4l3vich/capsulad');
  assert.equal(json.repository_id, '1454367395');
  assert.equal(json.workflow, '.github/workflows/release-apps.yml');
  assert.equal(json.commit_sha, APPS_COMMIT);
  assert.equal(lookup.calls.length, 1);
  const [{ url, init }] = lookup.calls;
  assert.match(
    url,
    new RegExp(`^https://api\\.github\\.com/repos/m4l3vich/capsulad/attestations/sha256:${APPS_DIGEST}\\?per_page=8$`),
  );
  assert.equal(init.redirect, 'error');
  assert.equal(init.headers.authorization, undefined);
  assert.equal(json.bundle_url, undefined);
});

test('first_party_core requires the capsulad executable subject name', async () => {
  const lookup = successfulLookup([coreBundle]);
  const handler = handlerWith({ fetchImpl: lookup.fetchImpl });

  const { status, json } = await call(handler, {
    kind: KIND_FIRST_PARTY_CORE,
    sha256: CORE_DIGEST,
  });

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.match(json.detail, /capsulad core executable/);
});

test('first_party_app rejects a core bundle subject', async () => {
  const lookup = successfulLookup([coreBundle]);
  const handler = handlerWith({ fetchImpl: lookup.fetchImpl });

  const { status, json } = await call(handler, {
    kind: KIND_FIRST_PARTY_APP,
    sha256: CORE_DIGEST,
  });

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.match(json.detail, /official app archive/);
});

test('missing or empty upstream attestations are not_found', async () => {
  const responses = [
    () => new Response('{"message":"Not Found"}', { status: 404 }),
    () => new Response('{"attestations":[]}', { status: 200 }),
  ];
  for (const makeResponse of responses) {
    const handler = handlerWith({ fetchImpl: async () => makeResponse() });
    const { status, json } = await call(handler, {
      kind: KIND_FIRST_PARTY_APP,
      sha256: APPS_DIGEST,
    });
    assert.equal(status, 200);
    assert.equal(json.status, STATUS_NOT_FOUND);
    assert.equal(json.sha256, APPS_DIGEST);
  }
});

test('upstream lookup failures are unavailable, not a verdict', async () => {
  const cases = [
    [
      'rate limit exhaustion',
      {
        fetchImpl: async () =>
          new Response('{"message":"API rate limit exceeded"}', {
            status: 403,
            headers: { 'x-ratelimit-remaining': '0' },
          }),
      },
      /rate limit/,
    ],
    ['HTTP 5xx', { fetchImpl: async () => new Response('', { status: 502 }) }, /HTTP 502/],
    [
      'missing attestations list',
      { fetchImpl: async () => new Response('{"message":"weird"}', { status: 200 }) },
      /no attestations list/,
    ],
    [
      'oversized response',
      { maxUpstreamBytes: 16, fetchImpl: async () => apiResponse([appsBundle]) },
      /size limit/,
    ],
    [
      'redirected response',
      {
        fetchImpl: async () => ({
          status: 200,
          ok: true,
          redirected: true,
          headers: new Headers(),
          body: null,
          text: async () => '',
        }),
      },
      /redirected/,
    ],
    [
      'transport failure',
      {
        fetchImpl: async () => {
          throw new TypeError('network down');
        },
      },
      /request failed/,
    ],
  ];
  for (const [name, overrides, pattern] of cases) {
    const { status, json } = await call(handlerWith(overrides), {
      kind: KIND_FIRST_PARTY_APP,
      sha256: APPS_DIGEST,
    });
    assert.equal(status, 503, name);
    assert.equal(json.status, STATUS_UNAVAILABLE, name);
    assert.equal(json.sha256, APPS_DIGEST, name);
    assert.match(json.detail, pattern, name);
  }
});

test('GitHub API timeout is unavailable', async () => {
  const handler = handlerWith({
    upstreamTimeoutMs: 20,
    fetchImpl: (_url, init) =>
      new Promise((_resolve, reject) => {
        const abort = () => reject(Object.assign(new Error('aborted'), { name: 'AbortError' }));
        if (init.signal.aborted) abort();
        else init.signal.addEventListener('abort', abort, { once: true });
      }),
  });

  const { status, json } = await call(handler, {
    kind: KIND_FIRST_PARTY_APP,
    sha256: APPS_DIGEST,
  });

  assert.equal(status, 503);
  assert.equal(json.status, STATUS_UNAVAILABLE);
  assert.match(json.detail, /timed out/);
});

test('github_attestation rejects digest, identity, workflow and signature mismatches', async () => {
  const cases = [
    ['wrong digest', { sha256: ZERO_DIGEST }, /does not cover the submitted digest/],
    ['wrong repository', { repository: 'attacker/repo' }, /repository does not match/],
    ['wrong declared workflow', { workflow: '.github/workflows/other.yml' }, /workflow does not match/],
    ['mismatched workflow ref pin', { workflow: '.github/workflows/release-apps.yml@refs/tags/apps-19990101' }, /workflow ref/],
    ['tampered DSSE payload', { bundle: JSON.stringify(tamperPayload(appsBundle)) }, /Sigstore verification failed/],
    ['tampered signature', { bundle: JSON.stringify(tamperSignature(appsBundle)) }, /Sigstore verification failed/],
    [
      'private-instance wrong repository',
      {
        sha256: PRIVATE_DIGEST,
        repository: 'attacker/repo',
        workflow: '.github/workflows/build-python.yml',
        bundle: JSON.stringify(privateBundle),
      },
      /repository does not match/,
    ],
    [
      'reusable-workflow wrong source repository',
      {
        sha256: REUSABLE_DIGEST,
        repository: 'attacker/repo',
        workflow: '.github/workflows/shared.yml',
        bundle: JSON.stringify(reusableBundle),
      },
      /repository does not match/,
    ],
    [
      'declared workflow path case mismatch',
      {
        sha256: REUSABLE_DIGEST,
        repository: 'malancas/attest-demo',
        workflow: '.github/workflows/Shared.yml',
        bundle: JSON.stringify(reusableBundle),
      },
      /workflow does not match/,
    ],
  ];
  for (const [name, overrides, pattern] of cases) {
    const req = githubRequest(overrides);
    const { status, json } = await call(handlerWith(), req);
    assert.equal(status, 200, name);
    assert.equal(json.status, STATUS_VERIFICATION_FAILED, name);
    assert.equal(json.sha256, req.sha256, name);
    assert.match(json.detail, pattern, name);
  }
});

test('JSONL bundles are checked independently and never combined', async () => {
  const jsonl = `${JSON.stringify(tamperPayload(appsBundle))}\n${JSON.stringify(appsBundle)}\n`;
  const { status, json } = await call(handlerWith(), githubRequest({ bundle: jsonl }));

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.repository_id, '1454367395');
});

test('all-invalid JSONL bundles fail as one verification', async () => {
  const jsonl = `${JSON.stringify(tamperPayload(appsBundle))}\n${JSON.stringify(tamperSignature(appsBundle))}\n`;
  const { status, json } = await call(handlerWith(), githubRequest({ bundle: jsonl }));

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
});

test('only the bounded number of upstream attestations is inspected', async () => {
  const forged = Array.from({ length: 8 }, () => tamperPayload(appsBundle));
  const lookup = successfulLookup([...forged, appsBundle]);
  const handler = handlerWith({ fetchImpl: lookup.fetchImpl, maxAttestations: 8 });

  const { status, json } = await call(handler, {
    kind: KIND_FIRST_PARTY_APP,
    sha256: APPS_DIGEST,
  });

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.equal(lookup.calls.length, 1);
});

test('Sigstore trusted root failure is unavailable', async () => {
  const handler = handlerWith({
    getTrustMaterial: async () => {
      throw new Error('TUF unavailable');
    },
  });

  const { status, json } = await call(handler, githubRequest());

  assert.equal(status, 503);
  assert.equal(json.status, STATUS_UNAVAILABLE);
  assert.match(json.detail, /trusted root is unavailable/);
});

test('trust material is resolved per check, replaced after TTL, and never stale', async () => {
  let clock = FIXED_NOW;
  let calls = 0;
  const replaced = { ...trustMaterial };
  const unusable = { ...trustMaterial, certificateAuthorities: [], tlogs: [] };
  const handler = handlerWith({
    now: () => clock,
    trustTtlMs: 60_000,
    getTrustMaterial: async () => {
      calls += 1;
      if (calls === 1) return trustMaterial;
      if (calls === 2) return replaced;
      if (calls === 3) return unusable;
      throw new Error('TUF outage');
    },
  });

  const first = await call(handler, githubRequest());
  assert.equal(first.status, 200);
  assert.equal(first.json.status, STATUS_VERIFIED);
  assert.equal(first.json.trusted_root_current, true);
  assert.equal(calls, 1);

  clock += 59_999;
  const cached = await call(handler, githubRequest());
  assert.equal(cached.json.status, STATUS_VERIFIED);
  assert.equal(calls, 1);

  clock += 1;
  const second = await call(handler, githubRequest());
  assert.equal(calls, 2);
  assert.equal(second.status, 200);
  assert.equal(second.json.status, STATUS_VERIFIED);
  assert.equal(second.json.trusted_root_current, true);

  clock += 60_000;
  const rejected = await call(handler, githubRequest());
  assert.equal(calls, 3);
  assert.equal(rejected.status, 200);
  assert.equal(rejected.json.status, STATUS_VERIFICATION_FAILED);

  clock += 60_000;
  const outage = await call(handler, githubRequest());
  assert.equal(calls, 4);
  assert.equal(outage.status, 503);
  assert.equal(outage.json.status, STATUS_UNAVAILABLE);
  assert.equal(outage.json.trusted_root_current, undefined);
});

test('a malformed bundle is rejected without consulting any trust provider', async () => {
  let publicCalls = 0;
  let privateCalls = 0;
  const handler = handlerWith({
    getTrustMaterial: async () => {
      publicCalls += 1;
      return trustMaterial;
    },
    getPrivateTrustMaterial: async () => {
      privateCalls += 1;
      throw new Error('private TUF unavailable');
    },
  });

  const { status, json } = await call(
    handler,
    githubRequest({ bundle: JSON.stringify({ mediaType: 'not-a-bundle' }) }),
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.match(json.detail, /not a valid Sigstore bundle/);
  assert.equal(publicCalls, 0);
  assert.equal(privateCalls, 0);
});

test('client cancellation aborts the upstream request', async () => {
  let upstreamSignal;
  let markStarted;
  const started = new Promise((resolve) => {
    markStarted = resolve;
  });
  const handler = handlerWith({
    fetchImpl: (_url, init) => {
      upstreamSignal = init.signal;
      markStarted();
      return new Promise((_resolve, reject) => {
        init.signal.addEventListener(
          'abort',
          () => reject(Object.assign(new Error('aborted'), { name: 'AbortError' })),
          { once: true },
        );
      });
    },
  });
  const req = makeReq({ kind: KIND_FIRST_PARTY_APP, sha256: APPS_DIGEST });
  const res = makeRes();
  const running = handler(req, res);
  await started;
  req.emit('aborted');
  await running;

  assert.equal(upstreamSignal.aborted, true);
  assert.equal(res.statusCode, 503);
});

test('optional GitHub token is sent only to the GitHub API', async () => {
  const lookup = successfulLookup([appsBundle]);
  const handler = handlerWith({
    fetchImpl: lookup.fetchImpl,
    githubToken: 'server-only-secret',
  });

  const { status, json, raw } = await call(handler, {
    kind: KIND_FIRST_PARTY_APP,
    sha256: APPS_DIGEST,
  });

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(lookup.calls[0].init.headers.authorization, 'Bearer server-only-secret');
  assert.doesNotMatch(raw, /server-only-secret/);
});

test('streamed request bodies are accepted', async () => {
  const lookup = successfulLookup([appsBundle]);
  const handler = handlerWith({ fetchImpl: lookup.fetchImpl });

  const { status, json } = await call(
    handler,
    { kind: KIND_FIRST_PARTY_APP, sha256: APPS_DIGEST },
    { stream: true },
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
});

test('request validation failures are HTTP 400', async (t) => {
  const cases = [
    ['unknown field', { kind: KIND_FIRST_PARTY_APP, sha256: APPS_DIGEST, extra: 1 }],
    ['missing kind', { sha256: APPS_DIGEST }],
    ['unknown kind', { kind: 'other', sha256: APPS_DIGEST }],
    ['uppercase digest', { kind: KIND_FIRST_PARTY_APP, sha256: APPS_DIGEST.toUpperCase() }],
    ['short digest', { kind: KIND_FIRST_PARTY_APP, sha256: 'abc' }],
    ['first-party repository', { kind: KIND_FIRST_PARTY_APP, sha256: APPS_DIGEST, repository: 'm4l3vich/capsulad' }],
    ['first-party workflow', { kind: KIND_FIRST_PARTY_APP, sha256: APPS_DIGEST, workflow: '.github/workflows/release-apps.yml' }],
    ['first-party bundle', { kind: KIND_FIRST_PARTY_CORE, sha256: APPS_DIGEST, bundle: '{}' }],
    ['missing bundle', { kind: KIND_GITHUB_ATTESTATION, sha256: APPS_DIGEST, repository: 'a/b' }],
    ['bad repository', { kind: KIND_GITHUB_ATTESTATION, sha256: APPS_DIGEST, repository: 'https://evil/x', bundle: '{}' }],
    ['bad workflow', { kind: KIND_GITHUB_ATTESTATION, sha256: APPS_DIGEST, repository: 'a/b', workflow: 'release.yml', bundle: '{}' }],
    ['path traversal workflow', { kind: KIND_GITHUB_ATTESTATION, sha256: APPS_DIGEST, repository: 'a/b', workflow: '.github/workflows/../../x.yml', bundle: '{}' }],
  ];

  for (const [name, body] of cases) {
    await t.test(name, async () => {
      const { status, json } = await call(handlerWith(), body);
      assert.equal(status, 400);
      assert.equal(json.status, 'invalid_request');
    });
  }
});

test('non-JSON and empty bodies are HTTP 400', async () => {
  const handler = handlerWith();
  for (const body of ['not json', '', '[]']) {
    const { status, json } = await call(handler, body);
    assert.equal(status, 400);
    assert.equal(json.status, 'invalid_request');
  }
});

test('oversized request body is HTTP 400 before parsing (pre-parsed and streamed)', async () => {
  const handler = handlerWith({ maxBodyBytes: 32 });
  for (const stream of [false, true]) {
    const { status, json } = await call(
      handler,
      { kind: KIND_FIRST_PARTY_APP, sha256: APPS_DIGEST },
      { stream },
    );
    assert.equal(status, 400);
    assert.equal(json.status, 'invalid_request');
    assert.match(json.detail, /size limit/);
  }
});

test('malformed JSONL bundle is a completed verification failure', async () => {
  const { status, json } = await call(
    handlerWith(),
    githubRequest({ bundle: '{"mediaType":"x"}\nnot json\n' }),
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.match(json.detail, /not valid JSON or JSONL/);
});

test('too many JSONL bundles are rejected as a completed failure', async () => {
  const line = JSON.stringify(appsBundle);
  const bundle = Array.from({ length: 9 }, () => line).join('\n');
  const { status, json } = await call(handlerWith(), githubRequest({ bundle }));

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.match(json.detail, /too many entries/);
});

test('unknown routes and methods do not verify anything', async () => {
  const handler = handlerWith();

  const unknown = await call(handler, undefined, { method: 'GET', url: '/nope' });
  assert.equal(unknown.status, 404);

  const deployment = await call(handler, undefined, {
    method: 'GET',
    url: '/api/v1/deployment',
  });
  assert.equal(deployment.status, 404);

  const method = await call(handler, undefined, { method: 'GET', url: VERIFY_PATH });
  assert.equal(method.status, 405);
  assert.equal(method.headers.allow, 'POST');
});

test('a valid request nonce is echoed in signed JSON outcomes', async () => {
  const nonce = Buffer.alloc(32, 7).toString('base64url');
  assert.equal(nonce.length, 43);
  const headers = { [NONCE_HEADER]: nonce };

  const invalid = await call(handlerWith(), {}, { headers });
  assert.equal(invalid.status, 400);
  assert.equal(invalid.json.status, 'invalid_request');
  assert.equal(invalid.json.nonce, nonce);

  const failed = await call(
    handlerWith(),
    githubRequest({ sha256: ZERO_DIGEST }),
    { headers },
  );
  assert.equal(failed.status, 200);
  assert.equal(failed.json.status, STATUS_VERIFICATION_FAILED);
  assert.equal(failed.json.nonce, nonce);

  const absent = await call(handlerWith(), githubRequest({ sha256: ZERO_DIGEST }));
  assert.equal(absent.status, 200);
  assert.ok(!Object.hasOwn(absent.json, 'nonce'));
});

test('a malformed request nonce is rejected without echoing it', async () => {
  for (const value of ['short', `${'A'.repeat(42)}=`, 'A'.repeat(44), 'A'.repeat(42)]) {
    const result = await call(handlerWith(), {}, {
      headers: { [NONCE_HEADER]: value },
    });
    assert.equal(result.status, 400);
    assert.equal(result.json.status, 'invalid_request');
    assert.equal(result.json.detail, 'invalid nonce');
    assert.ok(!Object.hasOwn(result.json, 'nonce'));
  }
});

test('GitHub private Sigstore issuer names are recognized', () => {
  assert.equal(isGithubPrivateIssuer('CN=fulcio.githubapp.com'), true);
  assert.equal(isGithubPrivateIssuer('CN=sigstore-intermediate,O=sigstore.dev'), false);
  assert.equal(isGithubPrivateIssuer(undefined), false);
});

test('environment-shaped token subjects keep the signed repository identity checks', () => {
  const identity = signedIdentity(appsBundle);
  const predicate = firstPartyPredicate(appsBundle);
  const request = {
    kind: KIND_FIRST_PARTY_APP,
    sha256: APPS_DIGEST,
    repository: 'm4l3vich/capsulad',
  };

  assert.equal(verifyCertificateIdentity(identity, request, predicate, 'public').ok, true);

  const environment = withOid(
    identity,
    '1.3.6.1.4.1.57264.1.24',
    'repo:m4l3vich/capsulad:environment:release',
  );
  assert.equal(verifyCertificateIdentity(environment, request, predicate, 'public').ok, true);
});

test('first-party policy requires the signed GitHub-hosted runner extension', () => {
  const identity = signedIdentity(appsBundle);
  const predicate = firstPartyPredicate(appsBundle);
  const request = {
    kind: KIND_FIRST_PARTY_APP,
    sha256: APPS_DIGEST,
    repository: 'm4l3vich/capsulad',
  };

  const selfHosted = verifyCertificateIdentity(
    withOid(identity, '1.3.6.1.4.1.57264.1.11', 'self-hosted'),
    request,
    predicate,
    'public',
  );
  assert.equal(selfHosted.ok, false);
  assert.match(selfHosted.reason, /GitHub-hosted/);

  const missing = verifyCertificateIdentity(
    {
      ...identity,
      oids: identity.oids.filter(
        (entry) => entry.oid.id.join('.') !== '1.3.6.1.4.1.57264.1.11',
      ),
    },
    request,
    predicate,
    'public',
  );
  assert.equal(missing.ok, false);

  const thirdParty = verifyCertificateIdentity(
    withOid(identity, '1.3.6.1.4.1.57264.1.11', 'self-hosted'),
    { ...request, kind: KIND_GITHUB_ATTESTATION },
    predicate,
    'public',
  );
  assert.equal(thirdParty.ok, true);
});

test('legal pull-request and SemVer build metadata refs are accepted', async () => {
  for (const ref of ['refs/pull/123/merge', 'refs/tags/apps-20261123+build.4']) {
    const { status, json } = await call(
      handlerWith(),
      githubRequest({
        workflow: `.github/workflows/release-apps.yml@${ref}`,
      }),
    );
    assert.equal(status, 200, ref);
    assert.equal(json.status, STATUS_VERIFICATION_FAILED, ref);
    assert.match(json.detail, /does not match the declared ref/, ref);
  }

  assert.ok(
    parseWorkflowUri(
      'https://github.com/m4l3vich/capsulad/.github/workflows/release-apps.yml@refs/pull/123/merge',
    ),
  );
  assert.ok(
    parseWorkflowUri(
      'https://github.com/m4l3vich/capsulad/.github/workflows/release-apps.yml@refs/tags/v1.2.3+build.4',
    ),
  );
});

test('real private-instance bundle verifies through the GitHub trust root', async () => {
  const { status, json } = await call(
    handlerWith(),
    githubRequest({
      sha256: PRIVATE_DIGEST,
      repository: 'actions/attest-demo',
      workflow: '.github/workflows/build-python.yml@refs/heads/main',
      bundle: JSON.stringify(privateBundle),
    }),
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.repository, 'actions/attest-demo');
  assert.equal(json.repository_id, '763287532');
  assert.equal(json.workflow, '.github/workflows/build-python.yml');
  assert.equal(json.workflow_ref, 'refs/heads/main');
  assert.equal(json.commit_sha, PRIVATE_COMMIT);
  assert.equal(json.verified_at_unix_ms, FIXED_NOW);
  assert.equal(json.trusted_root_current, true);
});

test('missing GitHub private trust root is unavailable, never verified', async () => {
  const handler = handlerWith({
    getPrivateTrustMaterial: async () => {
      throw new Error('GitHub TUF unavailable');
    },
  });

  const { status, json } = await call(
    handler,
    githubRequest({
      sha256: PRIVATE_DIGEST,
      repository: 'actions/attest-demo',
      workflow: '.github/workflows/build-python.yml',
      bundle: JSON.stringify(privateBundle),
    }),
  );

  assert.equal(status, 503);
  assert.equal(json.status, STATUS_UNAVAILABLE);
  assert.match(json.detail, /trusted root is unavailable/);
});

test('public-instance bundles never bypass the transparency-log requirement', async () => {
  const noTlog = structuredClone(appsBundle);
  delete noTlog.verificationMaterial.tlogEntries;
  let privateCalls = 0;
  const { status, json } = await call(
    handlerWith({
      getPrivateTrustMaterial: async () => {
        privateCalls += 1;
        throw new Error('private TUF unavailable');
      },
    }),
    githubRequest({ bundle: JSON.stringify(noTlog) }),
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.doesNotMatch(json.detail, /GitHub private/);
  assert.equal(privateCalls, 0);
});

test('github_attestation accepts an undeclared workflow from the requested repo', async () => {
  const request = githubRequest();
  delete request.workflow;
  const { status, json } = await call(handlerWith(), request);

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.workflow, '.github/workflows/release-apps.yml');
});

test('github_attestation accepts an exact workflow ref pin', async () => {
  const { status, json } = await call(
    handlerWith(),
    githubRequest({
      workflow: '.github/workflows/release-apps.yml@refs/tags/apps-20261123',
    }),
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
});

test('repository comparison is case-insensitive and reports signed case', async () => {
  const cases = [
    [githubRequest({ repository: 'M4L3VICH/Capsulad' }), 'm4l3vich/capsulad'],
    [
      githubRequest({
        sha256: REUSABLE_DIGEST,
        repository: 'MALANCAS/Attest-Demo',
        workflow: '.github/workflows/shared.yml',
        bundle: JSON.stringify(reusableBundle),
      }),
      'malancas/attest-demo',
    ],
  ];
  for (const [req, expectedRepo] of cases) {
    const { status, json } = await call(handlerWith(), req);
    assert.equal(status, 200);
    assert.equal(json.status, STATUS_VERIFIED);
    assert.equal(json.repository, expectedRepo);
  }
});

test('official app digest listed under both GNU and musl names verifies', async () => {
  const SIMON_DIGEST = 'aba36192427c5838414699c775f25429d44933ebf36fc04490445cafd1131469';
  const payload = JSON.parse(
    Buffer.from(appsBundle.dsseEnvelope.payload, 'base64').toString('utf8'),
  );
  assert.equal(
    payload.subject.filter((subject) => subject.digest.sha256 === SIMON_DIGEST).length,
    2,
  );

  const lookup = successfulLookup([appsBundle]);
  const handler = handlerWith({ fetchImpl: lookup.fetchImpl });
  const { status, json } = await call(handler, {
    kind: KIND_FIRST_PARTY_APP,
    sha256: SIMON_DIGEST,
  });

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.repository, 'm4l3vich/capsulad');
  assert.equal(json.commit_sha, APPS_COMMIT);

  const thirdParty = await call(handlerWith(), githubRequest({ sha256: SIMON_DIGEST }));
  assert.equal(thirdParty.status, 200);
  assert.equal(thirdParty.json.status, STATUS_VERIFIED);
  assert.equal(thirdParty.json.repository_id, '1454367395');
});

test('reusable-workflow attestation binds the source repository and commit', async () => {
  const certificate = X509Certificate.parse(
    Buffer.from(reusableBundle.verificationMaterial.certificate.rawBytes, 'base64'),
  );
  assert.match(certificate.subjectAltName, /github\/artifact-attestations-workflows/);
  assert.match(certificate.subjectAltName, /@09b495c3f12c7881b3cc17209a327792065c1a1d$/);

  const { status, json } = await call(
    handlerWith(),
    githubRequest({
      sha256: REUSABLE_DIGEST,
      repository: 'malancas/attest-demo',
      workflow: '.github/workflows/shared.yml@refs/heads/main',
      bundle: JSON.stringify(reusableBundle),
    }),
  );

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFIED);
  assert.equal(json.repository, 'malancas/attest-demo');
  assert.equal(json.repository_id, '804070735');
  assert.equal(json.workflow, '.github/workflows/shared.yml');
  assert.equal(json.workflow_ref, 'refs/heads/main');
  assert.equal(json.commit_sha, REUSABLE_COMMIT);
  assert.equal(json.trusted_root_current, true);
});

test('first-party kinds do not accept a third-party workflow subject', async () => {
  const lookup = successfulLookup([reusableBundle]);
  const handler = handlerWith({ fetchImpl: lookup.fetchImpl });
  const { status, json } = await call(handler, {
    kind: KIND_FIRST_PARTY_APP,
    sha256: REUSABLE_DIGEST,
  });

  assert.equal(status, 200);
  assert.equal(json.status, STATUS_VERIFICATION_FAILED);
  assert.match(json.detail, /official app archive/);
});

test('workflow path and ref comparisons are case-sensitive; repo is not', async () => {
  const base = 'https://github.com/Owner/Repo/.github/workflows/Build.yml@refs/heads/Main';
  assert.equal(
    sameWorkflowUri(base, 'https://github.com/owner/repo/.github/workflows/Build.yml@refs/heads/Main'),
    true,
  );
  assert.equal(
    sameWorkflowUri(base, 'https://github.com/owner/repo/.github/workflows/build.yml@refs/heads/Main'),
    false,
  );
  assert.equal(
    sameWorkflowUri(base, 'https://github.com/owner/repo/.github/workflows/Build.yml@refs/heads/main'),
    false,
  );
  assert.equal(
    parseWorkflowUri('https://github.com/o/r/.github/workflows/x.yml@09b495c3f12c7881b3cc17209a327792065c1a1d')?.ref,
    '09b495c3f12c7881b3cc17209a327792065c1a1d',
  );
  assert.equal(
    parseWorkflowUri('https://github.com/o/r/.github/workflows/../x.yml@refs/heads/main'),
    undefined,
  );
});
