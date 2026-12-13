<script setup>
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import ModalDialog from './ModalDialog.vue'
import { session } from '../lib/session.js'
import { socket } from '../lib/ws.js'
import { applyCoreUpdate, checkCoreUpdate, coreUpdateStatus } from '../lib/coreUpdate.js'

const { t } = useI18n()
const status = ref(null)
const checked = ref(null)
const error = ref('')
const statusError = ref('')
const checking = ref(false)
const applying = ref(false)
const confirmVersion = ref('')
const connected = ref(socket.state === 'open')
const active = computed(() => ['starting', 'downloading', 'deploying'].includes(status.value?.state))
const stateLabel = computed(() => {
  const state = status.value?.state
  return ['idle', 'starting', 'downloading', 'deploying', 'succeeded', 'failed'].includes(state)
    ? t(`coreUpdate.state.${state}`)
    : t('coreUpdate.state.unknown')
})
const canInstall = computed(() => connected.value && !statusError.value && ['idle', 'succeeded', 'failed'].includes(status.value?.state) && !checking.value && !applying.value && checked.value?.available && checked.value.latest)

let alive = false
let timer = null
let statusSequence = 0
let checkSequence = 0
let statusRequest = null
const controller = new AbortController()
let offState = null

function schedule() {
  clearTimeout(timer)
  if (alive && connected.value && active.value) timer = setTimeout(refresh, 3000)
}

async function refresh() {
  if (!alive || !connected.value || statusRequest) return
  clearTimeout(timer)
  const sequence = ++statusSequence
  statusRequest = coreUpdateStatus(controller.signal)
  try {
    const next = await statusRequest
    if (!alive || sequence !== statusSequence) return
    status.value = next
    statusError.value = ''
    if (active.value) {
      checked.value = null
      checkSequence++
    }
  } catch (err) {
    if (alive && sequence === statusSequence) statusError.value = err.message || t('coreUpdate.statusUnavailable')
  } finally {
    statusRequest = null
    if (sequence !== statusSequence && alive && connected.value && !applying.value) refresh()
    else schedule()
  }
}

async function check() {
  if (!connected.value || checking.value || applying.value || !['idle', 'succeeded', 'failed'].includes(status.value?.state) || statusError.value) return
  checking.value = true
  checked.value = null
  error.value = ''
  const sequence = ++checkSequence
  try {
    const result = await checkCoreUpdate(controller.signal)
    if (alive && sequence === checkSequence && connected.value) checked.value = result
  } catch (err) {
    if (alive && sequence === checkSequence) error.value = err.message || t('coreUpdate.checkFailed')
  } finally {
    if (alive) checking.value = false
  }
}

async function install() {
  const version = confirmVersion.value
  if (!canInstall.value || !version || version !== checked.value.latest) return
  applying.value = true
  error.value = ''
  checked.value = null
  checkSequence++
  statusSequence++
  clearTimeout(timer)
  try {
    const next = await applyCoreUpdate(version, controller.signal)
    if (alive) {
      status.value = next
      statusError.value = connected.value ? '' : t('coreUpdate.disconnected')
      confirmVersion.value = ''
    }
  } catch (err) {
    if (alive) {
      error.value = err.message || t('coreUpdate.applyUncertain')
      statusError.value = t('coreUpdate.applyUncertain')
      confirmVersion.value = ''
    }
  } finally {
    if (alive) {
      statusSequence++
      applying.value = false
      // A lost response is not proof that the worker did not start.
      if (connected.value) refresh()
    }
  }
}

onMounted(() => {
  alive = true
  offState = socket.on('state', (state) => {
    connected.value = state === 'open'
    if (!connected.value) {
      clearTimeout(timer)
      checkSequence++
      checked.value = null
      statusSequence++
      statusError.value = t('coreUpdate.disconnected')
    } else refresh()
  })
  if (connected.value) refresh()
  else statusError.value = t('coreUpdate.disconnected')
})
onUnmounted(() => {
  alive = false
  clearTimeout(timer)
  offState?.()
  controller.abort()
})
</script>

<template>
  <section class="flex flex-col gap-3 rounded-box bg-base-200/60 p-3 sm:p-4" aria-labelledby="core-update-title">
    <h2 id="core-update-title" class="card-title text-base">{{ $t('coreUpdate.title') }}</h2>
    <p class="text-sm">{{ $t('coreUpdate.current', { version: checked?.current || (status?.state === 'succeeded' && status.version) || session.version || '—' }) }}</p>
    <div role="status" aria-live="polite" class="text-sm">
      <p v-if="status">{{ stateLabel }}<template v-if="status.version"> · {{ status.version }}</template></p>
      <p v-else-if="!statusError">{{ $t('coreUpdate.loading') }}</p>
      <p v-if="status?.error" class="text-error break-words">{{ status.error }}</p>
      <p v-if="statusError" class="text-warning break-words">{{ $t('coreUpdate.statusUnavailable') }} {{ statusError }}</p>
      <p v-if="checked && !checked.available">{{ $t('coreUpdate.upToDate', { version: checked.latest }) }}</p>
      <p v-if="checked?.available">{{ $t('coreUpdate.available', { version: checked.latest }) }}</p>
    </div>
    <p v-if="error" class="text-sm text-error break-words" role="alert">{{ error }}</p>
    <div class="flex flex-wrap gap-2">
      <button type="button" class="btn btn-sm btn-outline" :disabled="!connected || !['idle', 'succeeded', 'failed'].includes(status?.state) || !!statusError || checking || applying" :aria-busy="checking" @click="check">
        {{ checking ? $t('coreUpdate.checking') : $t('coreUpdate.check') }}
      </button>
      <button v-if="statusError && connected" type="button" class="btn btn-sm btn-outline" @click="refresh">{{ $t('coreUpdate.refreshStatus') }}</button>
      <button v-if="checked?.available" type="button" class="btn btn-sm btn-warning" :disabled="!canInstall" @click="confirmVersion = checked.latest">{{ $t('coreUpdate.install') }}</button>
    </div>
    <ModalDialog v-if="confirmVersion" :title="$t('coreUpdate.confirmTitle')" :before-close="() => !applying" @close="confirmVersion = ''">
      <p class="text-sm">{{ $t('coreUpdate.confirmBody', { version: confirmVersion }) }}</p>
      <template #footer>
        <button type="button" class="btn btn-ghost" :disabled="applying" @click="confirmVersion = ''">{{ $t('common.cancel') }}</button>
        <button type="button" class="btn btn-warning" :disabled="!canInstall" :aria-busy="applying" @click="install">{{ $t('coreUpdate.install') }}</button>
      </template>
    </ModalDialog>
  </section>
</template>
