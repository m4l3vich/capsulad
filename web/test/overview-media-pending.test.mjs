import test from 'node:test'
import assert from 'node:assert/strict'
import { createRenderer, nextTick } from 'vue'
import OverviewView from '../src/views/OverviewView.vue'
import { socket } from '../src/lib/ws.js'
import { liveState } from '../src/lib/live.js'
import { i18n } from '../src/lib/i18n.js'
import { MediaAction, Topic } from '../src/proto/web_pb.js'

// Mount the real Overview component compiled for the client. The small host
// renderer avoids a browser/DOM dependency while preserving the compiled
// template's disabled bindings and click handlers.

function hostNode(type, text = '') {
  return {
    type,
    text,
    props: {},
    children: [],
    parent: null,
    addEventListener() {},
    removeEventListener() {}
  }
}

const renderer = createRenderer({
  patchProp(element, key, previous, value) {
    if (value == null) delete element.props[key]
    else element.props[key] = value
  },
  insert(child, parent, anchor) {
    child.parent = parent
    const index = anchor ? parent.children.indexOf(anchor) : -1
    if (index < 0) parent.children.push(child)
    else parent.children.splice(index, 0, child)
  },
  remove(child) {
    const siblings = child.parent?.children
    const index = siblings?.indexOf(child) ?? -1
    if (index >= 0) siblings.splice(index, 1)
    child.parent = null
  },
  createElement(type) {
    return hostNode(type)
  },
  createText(text) {
    return hostNode('#text', text)
  },
  createComment(text) {
    return hostNode('#comment', text)
  },
  setText(node, text) {
    node.text = text
  },
  setElementText(element, text) {
    element.children = text ? [hostNode('#text', text)] : []
    for (const child of element.children) child.parent = element
  },
  parentNode(node) {
    return node.parent
  },
  nextSibling(node) {
    const siblings = node.parent?.children || []
    return siblings[siblings.indexOf(node) + 1] || null
  }
})

function textOf(node) {
  return `${node.text || ''} ${node.children.map(textOf).join(' ')}`.replace(/\s+/g, ' ').trim()
}

function buttons(node, found = []) {
  if (node.type === 'button') found.push(node)
  for (const child of node.children) buttons(child, found)
  return found
}

function button(root, label) {
  const match = buttons(root).find((node) => textOf(node) === label)
  assert.ok(match, `missing ${label} button; rendered: ${buttons(root).map(textOf).join(' | ')}`)
  return match
}

function click(node) {
  assert.notEqual(node.props.disabled, true, `${textOf(node)} is disabled`)
  return node.props.onClick({ target: node, currentTarget: node })
}

function overview(playbackState) {
  return {
    revision: 0,
    apps: [{
      appId: 'org.example.stopped',
      displayName: 'Stopped app',
      launchArguments: [],
      actions: []
    }],
    runs: [],
    providers: [{
      appId: 'org.example.player',
      kind: 'app',
      players: [{
        playerId: 'player',
        playbackState,
        supportedActions: ['PLAY', 'PAUSE', 'SKIP_PREVIOUS', 'SKIP_NEXT']
      }]
    }]
  }
}

async function mountOverview(t, playbackState) {
  const original = {
    subscribe: socket.subscribe,
    request: socket.request,
    requestSnapshot: socket.requestSnapshot,
    liveState: liveState.value,
    document: globalThis.document
  }
  let current = overview(playbackState)
  let revision = 0
  let overviewHandler = null
  const snapshot = () => ({ revision: ++revision, overview: current })

  socket.subscribe = (topic, appId, handler) => {
    if (topic === Topic.TOPIC_OVERVIEW) overviewHandler = handler
    return () => {}
  }
  socket.requestSnapshot = async () => snapshot()
  globalThis.document = { addEventListener() {}, removeEventListener() {} }
  liveState.value = 'open'

  const root = hostNode('root')
  const app = renderer.createApp(OverviewView)
  app.use(i18n)
  app.mount(root)
  assert.ok(overviewHandler, 'Overview did not subscribe to its live topic')
  overviewHandler.onSnapshot(snapshot())
  await nextTick()

  t.after(() => {
    app.unmount()
    socket.subscribe = original.subscribe
    socket.request = original.request
    socket.requestSnapshot = original.requestSnapshot
    liveState.value = original.liveState
    if (original.document === undefined) delete globalThis.document
    else globalThis.document = original.document
  })

  return {
    root,
    publish(playbackState) {
      current = overview(playbackState)
      overviewHandler.onSnapshot(snapshot())
      return nextTick()
    }
  }
}

test('media and app launch pending stay independent on the real Overview controls', async (t) => {
  const view = await mountOverview(t, 'PLAYBACK_PAUSED')
  const requests = []
  socket.request = (command) => new Promise((resolve, reject) => {
    requests.push({ command, resolve, reject })
  })

  const play = button(view.root, 'play_arrow')
  const launch = button(view.root, 'play_arrow Launch')
  const playResult = click(play)
  await nextTick()

  assert.equal(requests.length, 1)
  assert.equal(requests[0].command.media.action, MediaAction.MEDIA_ACTION_PLAY)
  assert.equal(play.props.disabled, true, 'the pending media row is disabled')
  assert.equal(button(view.root, 'skip_next').props.disabled, true)
  assert.notEqual(launch.props.disabled, true, 'Play must not disable stopped-app Launch')

  // A real second activation is suppressed by the media gate even if invoked
  // directly, just as a browser would suppress it through the disabled button.
  await play.props.onClick({ target: play, currentTarget: play })
  assert.equal(requests.length, 1, 'duplicate Play sent another request')

  const launchResult = click(launch)
  await nextTick()
  assert.equal(requests.length, 2, 'media pending rejected Launch')
  assert.equal(requests[1].command.launch.appId, 'org.example.stopped')
  assert.equal(launch.props.disabled, true, 'Launch retains its own pending state')
  assert.equal(play.props.disabled, true)

  requests[0].reject(new Error('Play rejected'))
  await playResult
  await nextTick()
  assert.notEqual(play.props.disabled, true, 'failed Play leaves media pending stuck')
  assert.notEqual(button(view.root, 'skip_next').props.disabled, true)
  assert.equal(launch.props.disabled, true, 'failed Play cleared app launch pending')

  // Pause uses the same media path. Start it while Launch is still unresolved
  // to prove the independence in the other direction as well.
  await view.publish('PLAYBACK_PLAYING')
  const pause = button(view.root, 'pause')
  const pauseResult = click(pause)
  await nextTick()
  assert.equal(requests.length, 3, 'app pending rejected Pause')
  assert.equal(requests[2].command.media.action, MediaAction.MEDIA_ACTION_PAUSE)
  assert.equal(pause.props.disabled, true)
  assert.equal(launch.props.disabled, true)

  requests[2].resolve({})
  await pauseResult
  await nextTick()
  assert.notEqual(pause.props.disabled, true, 'successful Pause leaves media pending stuck')
  assert.equal(launch.props.disabled, true, 'successful Pause cleared app launch pending')

  requests[1].resolve({})
  await launchResult
  await nextTick()
  assert.notEqual(launch.props.disabled, true, 'successful Launch leaves app pending stuck')
  assert.notEqual(pause.props.disabled, true)
})
