<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { RefreshCw } from '@lucide/vue'
import { api } from '../services/api'

type Status = { sha256:string; expires?:string; serverExpires?:string; ips?:string[]; names?:string[] }
const endpoint = '/settings/https'
const status = ref<Status>()
const busy = ref(false)
const error = ref('')
const confirm = ref<'replace'|'remove'>()
const expired = computed(() => !!status.value?.expires && Date.parse(status.value.expires) <= Date.now())
const destinations = computed(() => [...(status.value?.ips ?? []), ...(status.value?.names ?? [])])
const httpsURL = computed(() => {
  const host = location.hostname.replace(/^\[|\]$/g, '')
  return destinations.value.includes(host) ? 'https://' + location.hostname + '/' : ''
})
async function update(enabled?:boolean) {
  if (busy.value) return
  const current = status.value
  busy.value = true
  error.value = ''
  confirm.value = undefined
  try {
    status.value = enabled === undefined || !current
      ? await api<Status>(endpoint)
      : await api<Status>(endpoint, 'PUT', {
          expectedSHA256:current.sha256, enabled
        })
  } catch (e) {
    status.value = undefined
    error.value = e instanceof Error ? e.message : '接続を確認してください'
  } finally {
    busy.value = false
  }
}
onMounted(() => update())
</script>

<template>
 <section class="panel local-https" :aria-busy="busy">
  <header class="panel-head">
   <h2>このNP1のHTTPS証明書</h2>
   <button class="icon-button" aria-label="証明書を再確認" :disabled="busy" @click="update()"><RefreshCw :size="17"/></button>
  </header>
  <div class="settings-body">
   <p v-if="error" role="alert">{{error}}</p>
   <template v-else-if="status">
    <p>このNP1の管理IPと機器名で共通の証明書を使います。各端末でルート証明書を一度信頼すれば、回線を切り替えても再設定は不要です。</p>
    <p>外部への発行依頼や公開記録はありません。自動更新のため、ルートの署名鍵をNP1内に保存します。</p>
    <template v-if="status.sha256">
     <p>ルートの有効期限 {{new Date(status.expires!).toLocaleDateString('ja-JP')}}<br>SHA-256 <code>{{status.sha256}}</code></p>
     <p v-if="destinations.length">対象の接続先 {{destinations.join('、')}}</p>
     <p v-if="status.serverExpires">サーバー証明書の有効期限 {{new Date(status.serverExpires).toLocaleDateString('ja-JP')}}（自動更新）</p>
     <p v-else-if="!expired">管理IPの取得後にサーバー証明書を自動作成します。</p>
     <p v-if="expired" role="alert">有効期限が切れました。証明書を作り直してください。</p>
     <p v-else>信頼できる経路で指紋を照合してからインストールしてください。iPhoneでは「設定 → 一般 → 情報 → 証明書信頼設定」でこのルートを信頼し、HTTPSで開き直します。</p>
     <div class="actions" v-if="!busy && !expired">
      <a class="primary" :href="'/api/v1'+endpoint+'/root.cer?sha256='+status.sha256">ルート証明書を取得</a>
      <a v-if="httpsURL" class="secondary" :href="httpsURL">HTTPSで開く</a>
     </div>
     <div class="actions" v-if="!confirm">
      <button class="secondary" :disabled="busy" @click="confirm='replace'">ルートを作り直す</button>
      <button class="secondary" :disabled="busy" @click="confirm='remove'">利用を停止</button>
     </div>
     <template v-else>
      <p>すべての端末に影響します。次の接続から今の証明書は使えません。各端末から古いルート証明書を削除してください。{{confirm==='replace'?'新しい証明書のインストールが必要です。':'標準の証明書に戻ります。'}}</p>
      <div class="actions">
       <button class="secondary" @click="confirm=undefined">キャンセル</button>
       <button class="primary" @click="update(confirm==='replace')">{{confirm==='replace'?'証明書を再作成':'停止する'}}</button>
      </div>
     </template>
    </template>
    <button v-else class="primary" :disabled="busy" @click="update(true)">このNP1のルート証明書を作成</button>
   </template>
   <p v-else>証明書を確認しています…</p>
  </div>
 </section>
</template>

<style scoped>
.local-https .settings-body { display:grid; gap:12px; grid-template-columns:minmax(0,1fr); justify-items:start; }
.local-https p { margin:0; font-size:14px; line-height:1.65; overflow-wrap:anywhere; min-width:0; max-width:100%; }
.local-https code { display:block; font-size:13px; }
.local-https .actions { display:flex; flex-wrap:wrap; gap:8px; }
.local-https a { text-decoration:none; }
</style>
