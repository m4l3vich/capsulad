import test from 'node:test'
import assert from 'node:assert/strict'
import enGB from '../src/locales/en-GB.json'
import ruRU from '../src/locales/ru-RU.json'
import { session } from '../src/lib/session.js'
import { applyCoreUpdate, checkCoreUpdate, coreUpdateStatus } from '../src/lib/coreUpdate.js'

test('core update requests use the session and pin the confirmed version', async (t) => {
  const original = globalThis.fetch
  const calls = []
  t.after(() => { globalThis.fetch = original; session.csrf = '' })
  session.csrf = 'token'
  globalThis.fetch = async (url, options) => {
    calls.push({ url, options })
    return { ok: true, json: async () => ({ state: 'starting' }) }
  }
  await coreUpdateStatus()
  await checkCoreUpdate()
  await applyCoreUpdate('v1.2.3')
  assert.deepEqual(calls.map((call) => call.url), ['/api/update/status', '/api/update/check', '/api/update/apply'])
  assert.equal(calls[2].options.credentials, 'same-origin')
  assert.equal(calls[2].options.headers['X-Capsulad-CSRF'], 'token')
  assert.deepEqual(JSON.parse(calls[2].options.body), { version: 'v1.2.3', confirm: true })
})

test('every core update state is localized, including idle', () => {
  const states = ['idle', 'starting', 'downloading', 'deploying', 'succeeded', 'failed', 'unknown']
  for (const state of states) {
    assert.equal(typeof enGB.coreUpdate.state[state], 'string')
    assert.equal(typeof ruRU.coreUpdate.state[state], 'string')
    assert.notEqual(enGB.coreUpdate.state[state], '')
    assert.notEqual(ruRU.coreUpdate.state[state], '')
  }
})

test('refusals retain the daemon error and unmount aborts requests', async (t) => {
  const original = globalThis.fetch
  t.after(() => { globalThis.fetch = original })
  globalThis.fetch = async () => ({ ok: false, status: 409, json: async () => ({ error: 'unmanaged installation' }) })
  await assert.rejects(checkCoreUpdate(), /unmanaged installation/)
  globalThis.fetch = (_url, { signal }) => new Promise((_resolve, reject) => {
    signal.addEventListener('abort', () => reject(new Error('aborted')), { once: true })
  })
  const controller = new AbortController()
  const pending = coreUpdateStatus(controller.signal)
  controller.abort()
  await assert.rejects(pending, /aborted/)
})
