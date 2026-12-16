<script setup lang="ts">
import { computed } from 'vue'
import { bytes } from '../services/api'
import { updateDuration as duration, type UpdateProgress, type UpdateStatus } from '../services/np1cc-update'

const props = defineProps<{
  phase: NonNullable<UpdateStatus['phase']>
  progress?: UpdateProgress
  reconnecting: boolean
}>()

const stages: Record<string, string> = {
  checking: '更新を確認中', preparing: '署名と更新元を確認中', storage: '空き容量と再利用できるファイルを確認中',
  binary: '本体をダウンロード中', models: '認識モデルをダウンロード中', archive: '配備一式をダウンロード中',
  downloading: 'ダウンロード中', unpacking: '本体を展開中', verifying: '配備ファイルを検証中',
  'self-test': '新しい本体を自己診断中', backup: '復旧用ファイルを準備中', stopping: 'サービスの切り替えを準備中',
  installing: 'ファイルを適用中', applying: '更新を適用中', restarting: 'サービスを再起動中',
  health: '更新後の動作を確認中', rollback: '直前の版に復旧中', cleanup: '一時ファイルを削除中',
}
const label = computed(() => stages[props.progress?.stage ?? ''] ?? stages[props.phase])
const percent = computed(() => {
  const p = props.progress
  if (!p?.total) return undefined
  return Math.min(100, Math.floor(100 * p.done / p.total))
})
const amount = computed(() => {
  const p = props.progress
  if (!p?.total) return ''
  return p.unit === 'files' ? `${p.done} / ${p.total} 件` : `${bytes(p.done)} / ${bytes(p.total)}`
})
</script>

<template>
  <div class="update-progress">
    <div class="heading">
      <strong role="status">{{ reconnecting ? '管理画面の再接続を待っています' : label }}</strong>
      <b v-if="percent != null">{{ percent }}%</b>
    </div>
    <progress :aria-label="label" :value="percent" max="100" />
    <div v-if="progress" class="metrics">
      <span v-if="reconnecting">切断前 · {{ label }}</span>
      <span v-if="amount">{{ amount }}</span>
      <span v-if="progress.bytesPerSecond && !reconnecting && percent !== 100">{{ bytes(progress.bytesPerSecond) }}/秒</span>
      <span v-if="progress.storage">{{ progress.storage === 'sd' ? 'SDカード' : '内部ストレージ' }}</span>
    </div>
    <div v-if="progress && !reconnecting" class="time">
      <span>経過 {{ duration(progress.elapsedSeconds) }}</span>
      <strong v-if="progress.remainingSeconds">この工程の残り 約{{ duration(progress.remainingSeconds) }}</strong>
      <span v-else-if="!progress.estimatedRemainingSeconds && percent != null && percent < 100">残り時間を計算中</span>
      <strong v-if="progress.estimatedRemainingSeconds" class="eta">更新完了まで 約{{ duration(progress.estimatedRemainingSeconds) }}</strong>
    </div>
    <div v-if="phase !== 'checking'" class="hint">更新が完了するまで電源と通信を維持し、<span class="card-warning">SDカード</span>を抜かないでください。</div>
  </div>
</template>

<style scoped>
.update-progress { box-sizing: border-box; width: 100%; padding: 16px; border: 1px solid var(--line-strong); border-radius: var(--radius-md); background: var(--paper); font-variant-numeric: tabular-nums; }
.heading, .metrics, .time { display: flex; align-items: baseline; flex-wrap: wrap; gap: 5px 14px; }
.heading, .time { justify-content: space-between; }
.heading { font-size: 14px; }
.heading b, .time strong { color: var(--accent); }
progress { display: block; width: 100%; height: 10px; margin: 10px 0; border: none; border-radius: 6px; overflow: hidden; accent-color: var(--accent); background: var(--line); }
progress::-webkit-progress-bar { background: var(--line); }
progress::-webkit-progress-value { background: var(--accent); border-radius: 6px; }
progress::-moz-progress-bar { background: var(--accent); }
progress:indeterminate { background: linear-gradient(90deg, var(--line) 25%, var(--accent), var(--line) 75%) 100% 0 / 200% 100%; animation: slide 2s linear infinite; }
progress:indeterminate::-webkit-progress-bar { background: transparent; }
@keyframes slide { to { background-position: -100% 0; } }
@media (prefers-reduced-motion: reduce) { progress:indeterminate { animation: none; background-position: center; } }
.metrics, .hint { color: var(--muted); }
.time { margin-top: 6px; }
.eta { flex-basis: 100%; }
.card-warning { white-space: nowrap; }
.hint { margin-top: 12px; font-size: 12px; line-height: 1.6; }
</style>
