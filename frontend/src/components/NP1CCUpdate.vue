<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { RefreshCw } from '@lucide/vue'
import { api, bytes, date } from '../services/api'
import { updateDuration, updateEndpoint as endpoint, type UpdateSettings as Settings, type UpdateStatus as Status } from '../services/np1cc-update'
import UpdateProgress from './UpdateProgress.vue'
const status = ref<Status>()
const draft = ref<Settings>({ mode: 'check', allow4G: false })
const error = ref('')
const changing = ref(false)
const confirming = ref('')
const waitingForWeb = ref(false)
const selectedVersion = ref('')
const candidates = computed(() => status.value?.candidates ?? (status.value?.latest && !status.value.latest.reason ? [status.value.latest] : []))
const selected = computed(() => candidates.value.find(item => item.version === selectedVersion.value))
const target = computed(() => selected.value ?? status.value?.latest)
const applyVersion = computed(() => status.value?.pendingVersion ?? selected.value?.version)
const dirty = computed(() => !!status.value && (draft.value.mode !== status.value.settings.mode || draft.value.allow4G !== status.value.settings.allow4G))
const busy = computed(() => changing.value || !!status.value?.phase)
let polling: ReturnType<typeof setInterval> | undefined
let reading = false
let requestGeneration = 0

function readStatus(value: Status, resetDraft = false) {
  if (!value.settings || typeof value.current !== 'string') throw new Error('更新サービスの応答を確認できません')
  if (resetDraft || !dirty.value) draft.value = { ...value.settings }
  status.value = value
  if (value.pendingVersion) selectedVersion.value = value.pendingVersion
  else if (!selected.value) selectedVersion.value = candidates.value[0]?.version ?? ''
  waitingForWeb.value = false
}

async function load() {
  if (reading || changing.value) return
  reading = true
  const generation = requestGeneration
  try {
    const value = await api<Status>(endpoint)
    if (generation === requestGeneration) readStatus(value)
  } catch {
    if (generation === requestGeneration && status.value?.phase) waitingForWeb.value = true
  } finally {
    reading = false
  }
}

async function submit(action: 'save' | 'check' | 'apply') {
  if (busy.value) return
  const version = confirming.value
  if (action === 'apply' && (!version || version !== applyVersion.value)) return
  confirming.value = ''
  changing.value = true
  requestGeneration++
  error.value = ''
  try {
    const value = action === 'save'
      ? await api<Status>(endpoint, 'PUT', draft.value)
      : await api<Status>(`${endpoint}/${action}`, 'POST',
        action === 'apply' && status.value?.candidates ? { version } : {})
    readStatus(value, action === 'save')
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : '操作に失敗しました'
  } finally {
    changing.value = false
  }
}

onMounted(() => {
  void load()
  polling = setInterval(load, 3000)
})
onUnmounted(() => clearInterval(polling))
</script>

<template>
  <section class="panel" aria-labelledby="np1cc-update-title">
    <div class="panel-head"><h2 id="np1cc-update-title"><RefreshCw :size="18"/>NP1 Control Center の更新</h2><span v-if="status" class="tag">v{{ status.current }}</span></div>
    <div class="settings-body">
      <template v-if="status">
        <label>自動更新モード
          <select v-model="draft.mode" :disabled="busy">
            <option value="immediate">新バージョンがあれば即時更新</option>
            <option value="next-boot">ダウンロードし、次回起動時に更新</option>
            <option value="check">更新確認のみ</option>
            <option value="off">更新しない</option>
          </select>
        </label>
        <label>更新に使う回線
          <select v-model="draft.allow4G" :disabled="busy">
            <option :value="false">Wi-Fi のみ</option>
            <option :value="true">Wi-Fi と 4G を許可</option>
          </select>
        </label>
        <button class="secondary" :disabled="!dirty || busy" @click="submit('save')">更新設定を保存</button>
        <p class="muted">最終確認 {{ date(status.lastChecked) }}</p>
        <label v-if="candidates.length && !status.pendingVersion">更新するバージョン
          <select v-model="selectedVersion" :disabled="busy || !!confirming">
            <option v-for="candidate in candidates" :key="candidate.version" :value="candidate.version">v{{ candidate.version }}</option>
          </select>
        </label>
        <p v-if="target">候補 v{{ target.version }}<template v-if="target.size"> · {{ bytes(target.size) }}</template></p>
        <p v-if="target?.reason">{{ target.reason }}</p>
        <details v-if="target?.notes"><summary>変更内容</summary><p class="update-notes">{{ target.notes }}</p></details>
        <p v-if="status.pendingVersion">v{{ status.pendingVersion }} をダウンロード済みです。</p>
        <p v-if="!waitingForWeb && !status.phase && status.result === 'error' && status.message" role="alert">{{ status.message }}</p>
        <UpdateProgress v-else-if="status.phase" :phase="status.phase" :progress="status.progress" :reconnecting="waitingForWeb" />
        <p v-else-if="status.message" role="status">
          {{ status.message }}
          <span v-if="status.result === 'updated' && status.durationSeconds">（所要時間 {{ updateDuration(status.durationSeconds) }}）</span>
        </p>
        <div class="update-actions">
          <button class="secondary" :disabled="busy || dirty" @click="submit('check')">更新を確認</button>
          <button class="primary" :disabled="busy || dirty || !applyVersion" @click="confirming = applyVersion ?? ''">即時更新を実行</button>
        </div>
        <div v-if="confirming" class="update-actions">
          <p>v{{ confirming }} に更新します。更新中は管理画面とライブ表示が一時切断します。本体の電源を維持してください。</p>
          <button class="secondary" @click="confirming = ''">キャンセル</button>
          <button class="primary" :disabled="busy || confirming !== applyVersion" @click="submit('apply')">更新を開始</button>
        </div>
      </template>
      <p v-else role="status">NP1CC 更新サービスの接続を確認しています。未導入の場合は初回設定が必要です。</p>
      <p v-if="error" role="alert">{{ error }}</p>
    </div>
  </section>
</template>

<style scoped>
.update-actions { display: flex; align-items: center; flex-wrap: wrap; gap: .5rem; }
.update-actions p { flex-basis: 100%; }
.update-notes { white-space: pre-wrap; overflow-wrap: anywhere; }
</style>
