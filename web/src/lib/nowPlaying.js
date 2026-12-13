// Now Playing card rules shared by the Overview view and its tests.
//
// The overview snapshot lists players that are playing, buffering (a started
// Play still waiting for audio) or paused and resumable; each row carries its
// own playbackState. The card is never optimistic: a Play the source has not
// acted on leaves the row paused. While such a Play is outstanding the row's
// Play control shows a bounded pending state, which ends when the snapshot
// shows the row active again, when the row leaves the card, or at the deadline,
// after which the row is simply paused again.

/** How long a Play on a paused row may stay pending before it falls back. */
export const RESUME_PENDING_MS = 10000

function state(player) {
  return String(player?.playbackState || '')
}

/** Playing or buffering: the row's control is Pause. */
export function isActive(player) {
  const s = state(player)
  return s.includes('PLAYING') || s.includes('BUFFERING')
}

export function isBuffering(player) {
  return state(player).includes('BUFFERING')
}

/**
 * What a pending Play on row `key` has become in a new provider list:
 * 'started' when the row is active, 'gone' when it left the card, otherwise
 * 'pending'. `keyOf(provider, player)` is the view's row key.
 */
export function resumeOutcome(providers, key, keyOf) {
  for (const provider of providers || []) {
    for (const player of provider?.players || []) {
      if (keyOf(provider, player) !== key) continue
      return isActive(player) ? 'started' : 'pending'
    }
  }
  return 'gone'
}

/**
 * One media command reply. The command settles only when the daemon's
 * MediaResult says it was accepted; a rejection carries the provider's own
 * detail, and a reply with no media result is never an acceptance. The caller
 * uses this before arming the pending Play state, so a rejected command cannot
 * leave a spinner behind.
 */
export function mediaReply(result) {
  const media = result?.media
  return {
    accepted: media?.accepted === true,
    detail: typeof media?.detail === 'string' ? media.detail : ''
  }
}
