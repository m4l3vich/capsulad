import test from 'node:test'
import assert from 'node:assert/strict'
import { isActive, isBuffering, mediaReply, resumeOutcome, RESUME_PENDING_MS } from '../src/lib/nowPlaying.js'

// The Now Playing card keeps a paused row with a Play control. A Play on it is
// pending until the snapshot shows the row active again; the card never shows
// "playing" on the command alone, and a pending Play falls back after a bounded
// deadline.

const keyOf = (provider, player) => `${provider.appId || provider.kind}:${player.playerId}`
const bt = (playbackState) => ({ kind: 'bluetooth', players: [{ playerId: 'bluetooth', playbackState }] })

test('playing and buffering rows are active; paused rows are not', () => {
  assert.equal(isActive({ playbackState: 'PLAYBACK_PLAYING' }), true)
  assert.equal(isActive({ playbackState: 'PLAYBACK_BUFFERING' }), true)
  assert.equal(isBuffering({ playbackState: 'PLAYBACK_BUFFERING' }), true)
  assert.equal(isActive({ playbackState: 'PLAYBACK_PAUSED' }), false)
  assert.equal(isActive(null), false)
})

test('a pending Play settles only on observed playback or when the row leaves', () => {
  const key = 'bluetooth:bluetooth'
  assert.equal(resumeOutcome([bt('PLAYBACK_PAUSED')], key, keyOf), 'pending')
  assert.equal(resumeOutcome([bt('PLAYBACK_PLAYING')], key, keyOf), 'started')
  assert.equal(resumeOutcome([bt('PLAYBACK_BUFFERING')], key, keyOf), 'started')
  assert.equal(resumeOutcome([], key, keyOf), 'gone')
  assert.equal(resumeOutcome(undefined, key, keyOf), 'gone')
  // Another provider playing does not settle this row.
  const other = { appId: 'org.example.radio', players: [{ playerId: 'radio', playbackState: 'PLAYBACK_PLAYING' }] }
  assert.equal(resumeOutcome([other, bt('PLAYBACK_PAUSED')], key, keyOf), 'pending')
  // A sibling player in the same provider is a different row: one playing
  // player does not settle a pending Play on another.
  const multi = {
    appId: 'org.example.jukebox',
    players: [
      { playerId: 'one', playbackState: 'PLAYBACK_PLAYING' },
      { playerId: 'two', playbackState: 'PLAYBACK_PAUSED' }
    ]
  }
  assert.equal(resumeOutcome([multi], keyOf(multi, multi.players[1]), keyOf), 'pending')
})

test('the pending deadline is bounded', () => {
  assert.ok(RESUME_PENDING_MS > 0 && RESUME_PENDING_MS <= 15000)
})

test('a media reply is accepted only when the daemon says so', () => {
  assert.deepEqual(mediaReply({ media: { accepted: true } }), { accepted: true, detail: '' })
  assert.deepEqual(mediaReply({ media: { accepted: false, detail: 'player is stopping' } }),
    { accepted: false, detail: 'player is stopping' })
  // A rejected reply still carries the provider's detail for the toast.
  assert.equal(mediaReply({ media: { accepted: false, detail: 'no such player' } }).detail, 'no such player')
  // An absent result or media result never counts as acceptance.
  assert.equal(mediaReply(null).accepted, false)
  assert.equal(mediaReply({}).accepted, false)
  assert.equal(mediaReply({ media: null }).accepted, false)
})
