<script setup lang="ts">
import {computed, onMounted, onUnmounted, ref} from 'vue'
import {RadioTower, Video, VideoOff, WifiOff} from '@lucide/vue'
import type {Summary} from '../services/api'

const props = defineProps<{summary: Summary}>()
const now = ref(Date.now())
let timer: ReturnType<typeof setInterval>
onMounted(() => { timer = setInterval(() => { now.value = Date.now() }, 5000) })
onUnmounted(() => clearInterval(timer))

function available(key: string) {
  const value = props.summary[key]
  return value?.status === 'available' ? value.data : undefined
}
const recording = computed(() => {
  const data = available('recording')
  const at = Date.parse(data?.writingObservedAt || props.summary.recording?.observedAt || '')
  const age = now.value - at
  if (!data || data.writingReason || !Number.isFinite(age) || age > 30000 || age < -2000) return
  return data.writing
})
const recLabel = computed(() => recording.value === true ? '録画中' : recording.value === false ? '録画停止中' : '録画状態未取得')
const ap = computed(() => available('hotspot')?.enabled)
const apLabel = computed(() => ap.value === true ? 'AP稼働中' : ap.value === false ? 'AP停止中' : 'AP状態未取得')
const state = computed(() => available('wifi')?.wpa_state)
const linked = computed(() => state.value === 'COMPLETED')
function level(value: unknown, thresholds: number[]) {
  if (typeof value !== 'number' || !Number.isFinite(value) || value >= 0 || value < -160) return
  return {dbm: value, bars: 1 + thresholds.filter(t => value >= t).length}
}
const lte = computed(() => level(available('modem')?.rsrp, [-110, -100, -90]))
const wifi = computed(() => linked.value ? level(available('wifi')?.signalDBm, [-80, -70, -60]) : undefined)
const lteLabel = computed(() => lte.value ? `LTE RSRP ${lte.value.dbm} dBm` : 'LTE電波強度未取得')
const wifiLabel = computed(() => wifi.value ? `Wi-Fi RSSI ${wifi.value.dbm} dBm` :
  linked.value ? 'Wi-Fi接続中・電波強度未取得' : state.value ? 'Wi-Fi未接続' : 'Wi-Fi状態未取得')
</script>

<template>
  <div class="device-indicators" role="group" aria-label="録画と無線の状態">
    <span role="img" :aria-label="recLabel" :title="recLabel" :class="{live: recording === true}">
      <VideoOff v-if="recording === false" /><Video v-else /><small>REC</small>
    </span>
    <span role="img" :aria-label="lteLabel" :title="lteLabel" :class="{on: lte}">
      <svg viewBox="0 0 24 24" aria-hidden="true">
        <rect v-for="i in 4" :key="i" :x="i*6-5" :y="22-i*5" width="4" :height="i*5" rx="1"
              fill="currentColor" :opacity="i <= (lte?.bars ?? 0) ? 1 : .24"/>
      </svg><small>LTE</small>
    </span>
    <span role="img" :aria-label="wifiLabel" :title="wifiLabel" :class="{on: linked}">
      <WifiOff v-if="state && !linked"/>
      <svg v-else viewBox="0 0 24 24" aria-hidden="true">
        <circle cx="12" cy="20" r="1.8" fill="currentColor"/>
        <path v-for="(d,i) in ['M8 15 Q12 11 16 15','M5 11 Q12 5 19 11','M2 7 Q12 -1 22 7']" :key="d"
              :d="d" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round"
              :opacity="i+2 <= (wifi?.bars ?? 0) ? 1 : .24"/>
      </svg><small>Wi-Fi</small>
    </span>
    <span role="img" :aria-label="apLabel" :title="apLabel" :class="{on: ap === true}">
      <RadioTower/><small>AP</small>
    </span>
  </div>
</template>

<style>
.device-indicators{display:flex;align-items:center;gap:6px;flex:none;color:var(--muted)}
.device-indicators>span{display:grid;justify-items:center;width:26px;gap:2px}
.device-indicators svg{width:19px;height:19px}
.device-indicators small{font:600 9px/1 system-ui;white-space:nowrap}
.device-indicators .live{color:var(--bad,#c43c48)}
.device-indicators .on{color:var(--accent,#087b71)}
.workspace>.device-indicators{justify-content:flex-end;margin:12px 32px 0}
.mobile-toolbar>.device-indicators{margin-left:auto;gap:2px}
.mobile-toolbar>.device-indicators+.connection{margin-left:0;font-size:0;gap:0}
@media(max-width:420px){
  .mobile-toolbar:has(.device-indicators){gap:6px}
  .mobile-toolbar:has(.device-indicators) .brand-mark{display:none}
  .mobile-toolbar .device-indicators>span{width:22px}
}
</style>
