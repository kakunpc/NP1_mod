<script setup lang="ts">
import {computed,nextTick,onMounted,onUnmounted,ref,watch} from 'vue'
import {AlertTriangle,CheckCircle2,ChevronDown,Cloud,Download,FileInput,ExternalLink,MapPin,RefreshCw,RotateCcw,Search,Upload,UserPlus} from '@lucide/vue'
import {api,apiUpload,bytes} from '../services/api'
import {VectorMap,collection,feature,type LatLon} from '../services/vector-map'
import {jstDay,plateSerial,type NumberShareSighting,type NumberShareSightings,type NumberShareStatus,type NumberShareUpload,type NumberShareVehicle,type NumberShareVehicles} from '../services/plate'

const status=ref<NumberShareStatus>(),items=ref<NumberShareSighting[]>([]),vehicles=ref<NumberShareVehicle[]>([]),categories=ref<string[]>([])
const endpoint=ref(''),enabled=ref(false),key=ref(''),showKey=ref(false),clearKey=ref(false),query=ref(''),scope=ref<'all'|'mine'|'others'>('all'),matchStatus=ref('')
const managementURL=ref(''),adminKey=ref(''),showAdminKey=ref(false),clearAdminKey=ref(false)
const userHandle=ref(''),bootstrapKey=ref(''),showBootstrapKey=ref(false),registering=ref(false)
const vehicleQuery=ref(''),serial=ref(''),category=ref('')
const exportFrom=ref(jstDay(-6)),exportTo=ref(jstDay(0))
const emit=defineEmits<{imported:[]}>()
const exportAll=ref(false)
const fields={images:'保存画像',location:'検出位置',track:'走行軌跡',recordings:'録画ファイル名・再生位置',share:'NumberShare照合結果',matches:'条件の一致・発話履歴'}
const included=ref(Object.keys(fields))
const exportURL=computed(()=>{
 const span=Date.parse(exportTo.value)-Date.parse(exportFrom.value)
 if(!exportAll.value&&!(span>=0&&span<=366*86400000))return ''
 const params=new URLSearchParams(exportAll.value?{all:'true'}:{from:exportFrom.value,to:exportTo.value})
 for(const field of Object.keys(fields))if(!included.value.includes(field))params.set(field,'false')
 return '/api/v1/plate/records/export?'+params
})
const importFile=ref<File>(),importing=ref(false),importResult=ref(''),importError=ref('')
const importInput=ref<HTMLInputElement>()
function chooseArchive(){
 importResult.value=importError.value=''
 importFile.value=importInput.value?.files?.[0]
 if(importFile.value&&importFile.value.size>1024**3){
  importError.value='ZIPは1 GiB以内にしてください。期間を分けるか、保存画像を除外してエクスポートしてください。'
  importFile.value=undefined
 }
}
async function importArchive(){
 if(!importFile.value||importing.value)return
 importing.value=true
 importResult.value=importError.value=''
 try{
  const result=await apiUpload<{imported:number;skipped:number;images:number}>('/plate/records/import',importFile.value,'application/zip')
  importResult.value=`検出記録 ${result.imported}件・画像 ${result.images}枚を取り込みました。重複 ${result.skipped}件をスキップしました。`
  if(importInput.value)importInput.value.value=''
  importFile.value=undefined
  if(result.imported)emit('imported')
 }catch(e){importError.value=message(e)}finally{importing.value=false}
}
const uploadFrom=ref(jstDay(-6)),uploadTo=ref(jstDay(0)),uploading=ref(false)
const loading=ref(false),saving=ref(false),checking=ref(false),error=ref(''),notice=ref(''),syncedAt=ref(''),online=ref(true)
const configOpen=ref(true)
const mapEl=ref<HTMLElement>(),selected=ref('')
let map:VectorMap|undefined,statusTimer:ReturnType<typeof setInterval>|undefined
let configOpenInitialized=false
const message=(e:unknown)=>e instanceof Error?e.message:String(e)
const time=(v?:string)=>v?new Date(v).toLocaleString('ja-JP',{timeZone:'Asia/Tokyo',month:'numeric',day:'numeric',hour:'2-digit',minute:'2-digit'}):'—'
const display=(p:NumberShareSighting['plate']|NumberShareVehicle)=>[p.region,p.classification_number,p.hiragana,plateSerial(p.serial_number)].filter(Boolean).join(' ')
const located=computed(()=>items.value.filter(item=>item.location))

async function loadStatus(){
 try{const first=!status.value;status.value=await api<NumberShareStatus>('/plate/share/status');if(first){endpoint.value=status.value.config.endpoint||'https://nmch.jp/app/numbershare/api/';enabled.value=status.value.config.enabled;key.value=status.value.config.apiKey||'';managementURL.value=status.value.config.managementUrl||'https://nmch.jp/app/numbershare/';adminKey.value=status.value.config.adminApiKey||'';userHandle.value=status.value.config.userHandle||''}if(!configOpenInitialized){configOpen.value=!status.value.config.keyConfigured;configOpenInitialized=true}}catch(e){error.value=message(e)}
}
async function saveConfig(){
 if(!status.value)return;saving.value=true;error.value=''
 try{const body:{expectedRevision:number;enabled:boolean;endpoint:string;key?:string}={expectedRevision:status.value.config.revision,enabled:enabled.value,endpoint:endpoint.value};if(clearKey.value)body.key='';else if(key.value)body.key=key.value
  const saved=await api<{revision:number}>('/plate/share/config','PUT',body);const management:{expectedRevision:number;managementUrl:string;key?:string}={expectedRevision:saved.revision,managementUrl:managementURL.value};if(clearAdminKey.value)management.key='';else if(adminKey.value)management.key=adminKey.value
  await api('/plate/share/management','PUT',management);key.value='';adminKey.value='';clearKey.value=false;clearAdminKey.value=false;notice.value='NumberShare API設定を保存しました';status.value=undefined;await loadStatus()
 }catch(e){error.value=message(e)}finally{saving.value=false}
}
async function register(){
 if(!status.value)return;registering.value=true;error.value=''
 try{const result=await api<{userHandle:string}>('/plate/share/register','POST',{expectedRevision:status.value.config.revision,endpoint:endpoint.value,userHandle:userHandle.value,bootstrapKey:bootstrapKey.value});bootstrapKey.value='';showBootstrapKey.value=false;notice.value=`${result.userHandle} として初回登録しました。発行された機器用認証キーを保存しました`;status.value=undefined;await loadStatus()}
 catch(e){error.value=message(e)}finally{registering.value=false}
}
async function copyManagementKey(){
 const value=adminKey.value||status.value?.config.adminApiKey||''
 try{if(value)await navigator.clipboard.writeText(value);notice.value=value?'管理画面用キーをコピーしました。開いた画面のログイン欄へ貼り付けてください':'管理画面を開きました'}catch{notice.value='管理画面を開きました。保存キーはAPI設定で表示できます'}
}
async function check(){checking.value=true;error.value='';try{const r=await api<{identity?:{user_handle?:string}}>('/plate/share/check','POST');notice.value=r.identity?.user_handle?`接続しました（匿名ID: ${r.identity.user_handle}）`:'APIへ接続しました'}catch(e){error.value=message(e)}finally{checking.value=false}}
async function retry(id:string){try{await api('/plate/share/retry/'+encodeURIComponent(id),'POST');notice.value='再送待ちへ戻しました';await loadStatus()}catch(e){error.value=message(e)}}
async function uploadRange(){
 uploading.value=true;error.value=''
 try{const result=await api<NumberShareUpload>('/plate/share/upload','POST',{from:uploadFrom.value,to:uploadTo.value})
  notice.value=result.queued||result.requeued?`${result.queued}件を追加、${result.requeued}件を再送待ちへ戻しました${result.existing?`（登録済み ${result.existing}件）`:''}`:`対象${result.total}件はすべて送信済みまたは送信待ちです`
  await loadStatus();await loadShared()
 }catch(e){error.value=message(e)}finally{uploading.value=false}
}
async function loadShared(){
 loading.value=true;error.value='';try{const q=new URLSearchParams();if(query.value.trim())q.set('q',query.value.trim());if(scope.value!=='all')q.set('scope',scope.value);if(matchStatus.value)q.set('matchStatus',matchStatus.value)
  const result=await api<NumberShareSightings>('/plate/share/sightings?'+q);items.value=result.items;syncedAt.value=result.syncedAt;selected.value='';render()
 }catch(e){items.value=[];error.value=message(e);render()}finally{loading.value=false}
}
async function searchVehicles(){
 error.value='';try{const q=new URLSearchParams();if(vehicleQuery.value.trim())q.set('q',vehicleQuery.value.trim());if(serial.value.trim())q.set('serialNumber',serial.value.trim());if(category.value)q.set('category',category.value)
  const result=await api<NumberShareVehicles>('/plate/share/vehicles?'+q);vehicles.value=result.items;categories.value=result.categories||[]
 }catch(e){vehicles.value=[];error.value=message(e)}
}
function popup(item:NumberShareSighting){const node=document.createElement('div'),title=document.createElement('strong'),meta=document.createElement('div');title.textContent=display(item.plate);meta.textContent=`${item.mine?'自分の検知':'共有された検知'} · ${time(item.observed_at)}`;node.append(title,meta);return node}
function render(){if(!map)return;const points=located.value.map(item=>feature({type:'Point',coordinates:[item.location!.longitude,item.location!.latitude]},{id:item.event_id,mine:item.mine,selected:item.event_id===selected.value}))
 const layer=(mine:boolean)=>({id:mine?'share-mine':'share-others',type:'circle' as const,source:'number-share',filter:['==',['get','mine'],mine] as any,paint:{'circle-radius':['case',['get','selected'],11,mine?8:6] as any,'circle-color':mine?'#e8590c':'#397fd7','circle-stroke-color':'#fff','circle-stroke-width':['case',['get','selected'],3,1.5] as any,'circle-opacity':.9}})
 map.setOverlay('number-share',collection(points),[layer(false),layer(true)]);map.background(online.value&&points.length>0)
 if(points.length)map.fit(located.value.map(item=>[item.location!.latitude,item.location!.longitude] as LatLon),16)
}
function select(item:NumberShareSighting){selected.value=item.event_id;render();if(item.location&&map){const point:LatLon=[item.location.latitude,item.location.longitude];map.centre(point);map.popup(point,popup(item))}}
function initMap(){if(map||!mapEl.value)return;map=new VectorMap({view:'plates',container:mapEl.value});map.map.on('click',event=>{const hit=map?.features(event,['share-mine','share-others'])[0];const item=items.value.find(value=>value.event_id===String(hit?.properties.id));if(item)select(item)});render()}
watch(online,render)
watch(notice,value=>{if(value)setTimeout(()=>notice.value='',4000)})
onMounted(async()=>{await loadStatus();await nextTick();initMap();if(status.value?.config.keyConfigured){await Promise.all([loadShared(),searchVehicles()])}statusTimer=setInterval(loadStatus,5000)})
onUnmounted(()=>{if(statusTimer)clearInterval(statusTimer);map?.destroy()})
</script>

<template>
 <div class="plate-share">
  <div v-if="error" class="banner error" role="alert"><AlertTriangle :size="16"/><span>{{error}}</span></div>
  <div v-if="notice" class="banner success" role="status"><CheckCircle2 :size="16"/>{{notice}}</div>
  <section class="panel share-config">
   <div class="panel-head"><h2><Cloud :size="18"/>NumberShare API</h2><div class="share-config-head-actions"><span v-if="status" class="share-state" :class="status.config.enabled?'on':'off'">{{status.config.enabled?'リアルタイム送信中':'送信停止中'}}</span><button class="icon-button share-config-toggle" :aria-expanded="configOpen" :aria-label="configOpen?'API設定を閉じる':'API設定を開く'" @click="configOpen=!configOpen"><ChevronDown :size="18"/></button></div></div>
   <div v-show="configOpen" class="share-panel-body share-config-body">
   <div class="share-config-grid">
    <label class="share-endpoint">APIエンドポイント<input v-model.trim="endpoint" type="url" placeholder="https://example.jp/api/" autocomplete="off" spellcheck="false"></label>
    <label>認証キー<input v-model="key" :type="showKey?'text':'password'" placeholder="APIキーを入力" :disabled="clearKey" autocomplete="off" spellcheck="false"></label>
    <label class="plate-check"><input v-model="showKey" type="checkbox">認証キーを表示する</label>
    <label class="share-endpoint">管理画面URL<input v-model.trim="managementURL" type="url" placeholder="https://example.jp/numbershare/" autocomplete="off" spellcheck="false"></label>
    <label>管理画面用キー<input v-model="adminKey" :type="showAdminKey?'text':'password'" placeholder="管理用APIキーを入力" :disabled="clearAdminKey" autocomplete="off" spellcheck="false"></label>
    <label class="plate-check"><input v-model="showAdminKey" type="checkbox">管理画面用キーを表示する</label>
    <label class="plate-check"><input v-model="enabled" type="checkbox">検知をリアルタイム送信する</label>
    <label v-if="status?.config.keyConfigured" class="plate-check"><input v-model="clearKey" type="checkbox">保存済みキーを削除する</label>
    <label v-if="status?.config.adminKeyConfigured" class="plate-check"><input v-model="clearAdminKey" type="checkbox">保存済み管理キーを削除する</label>
   </div>
   <div v-if="status&&!status.config.keyConfigured" class="share-registration">
    <div><h3><UserPlus :size="17"/>初回登録</h3><p>本人が決めた匿名ユーザーIDと、運用者から配布された接続用キー（DEVICE_API_KEY）を入力します。本名や他サービスと共通のIDは使わないでください。登録後に発行された機器用認証キーと復旧情報は端末へ保存します。</p></div>
    <div class="share-registration-grid">
     <label>匿名ユーザーID<input v-model.trim="userHandle" placeholder="例: sky_4821" maxlength="24" autocomplete="off" spellcheck="false"></label>
     <label>接続用キー（DEVICE_API_KEY）<input v-model="bootstrapKey" :type="showBootstrapKey?'text':'password'" placeholder="DEVICE_API_KEY" autocomplete="off" spellcheck="false"></label>
    </div>
    <label class="plate-check"><input v-model="showBootstrapKey" type="checkbox">接続用キーを表示する</label>
    <button class="primary" :disabled="registering||!endpoint||!userHandle||!bootstrapKey" @click="register"><UserPlus :size="14"/>{{registering?'登録中…':'APIキーを取得して保存'}}</button>
   </div>
   <p class="hint">保存済みの認証キーを読み込み、通常は伏せ字で表示します。「認証キーを表示する」を選んだときだけ平文表示します。HTTPS証明書の検証は常に有効です。</p>
   <div class="share-actions"><a v-if="status?.config.adminKeyConfigured&&managementURL" class="secondary share-management-link" :href="managementURL" target="_blank" rel="noopener noreferrer" @click="copyManagementKey"><ExternalLink :size="14"/>キーをコピーして管理画面を開く</a><button class="secondary" :disabled="!status?.config.keyConfigured||checking" @click="check"><RefreshCw :size="14"/>{{checking?'確認中…':'接続を確認'}}</button><button class="primary" :disabled="!status||saving" @click="saveConfig">{{saving?'保存中…':'設定を保存'}}</button></div>
   </div>
  </section>

  <section class="panel share-history">
   <div class="panel-head"><h2>APIの全検知履歴</h2></div>
   <div class="share-panel-body">
   <div class="plate-toolbar">
    <label class="plate-search">ナンバーで検索<input v-model="query" type="search" placeholder="番号・地域・分類・かな"></label>
    <label>表示<select v-model="scope"><option value="all">すべて</option><option value="mine">自分の検知</option><option value="others">他の利用者</option></select></label>
    <label>照合<select v-model="matchStatus"><option value="">すべて</option><option value="exact">確定一致</option><option value="candidate">候補</option><option value="none">一致なし</option></select></label>
    <label class="plate-check"><input v-model="online" type="checkbox">地図の背景を表示</label>
    <button class="secondary compact" :disabled="loading||!status?.config.keyConfigured" @click="loadShared"><RefreshCw :size="14"/>{{loading?'受信中…':'APIから全件受信'}}</button>
   </div>
   <p class="plate-count">{{loading?'APIの全ページを受信中…':`${items.length}件 · 地図に表示 ${located.length}件`}}<span v-if="syncedAt"> · 受信 {{time(syncedAt)}}</span></p>
   <div class="plate-split">
    <div class="plate-map-wrap"><div class="plate-map-frame"><div ref="mapEl" class="plate-map share-map" role="region" aria-label="共有されたナンバーの地図"></div><div v-if="!loading&&!located.length" class="plate-map-placeholder"><MapPin :size="24"/><strong>位置のある共有情報はありません</strong></div></div><div class="plate-legend"><span><i class="dot share-other"></i>他の利用者</span><span><i class="dot share-own"></i>自分</span></div></div>
    <div class="plate-list share-list"><button v-for="item in items" :key="item.event_id" :class="['share-item',{mine:item.mine,selected:item.event_id===selected}]" @click="select(item)"><strong>{{display(item.plate)}}</strong><span><b>{{item.mine?'自分':'他の利用者'}}</b> · {{time(item.observed_at)}} · {{item.match_status==='exact'?'確定一致':item.match_status==='candidate'?'候補':'一致なし'}}</span><small>{{item.location?'位置あり':'位置なし'}}</small></button><p v-if="!loading&&!items.length" class="plate-empty">条件に一致する共有情報はありません。</p></div>
   </div>
   </div>
  </section>

  <section class="panel share-vehicles">
   <div class="panel-head"><h2>登録車両を検索</h2></div>
   <div class="share-panel-body">
   <div class="plate-toolbar"><label class="plate-search">地域・コメント<input v-model="vehicleQuery" type="search" placeholder="部分一致"></label><label>一連指定番号<input v-model="serial" placeholder="12-34"></label><label>カテゴリ<select v-model="category"><option value="">すべて</option><option v-for="value in categories" :key="value">{{value}}</option></select></label><button class="secondary compact" :disabled="!status?.config.keyConfigured" @click="searchVehicles"><Search :size="14"/>検索</button></div>
   <div class="share-vehicle-grid"><article v-for="vehicle in vehicles" :key="vehicle.id"><strong>{{display(vehicle)}}</strong><span>{{vehicle.category}} · 検知 {{vehicle.sightings}}回 · 最終 {{time(vehicle.last_seen)}}</span><p v-if="vehicle.comment">{{vehicle.comment}}</p></article></div>
   <p v-if="!vehicles.length" class="plate-empty">条件に一致する登録車両はありません。</p>
   </div>
  </section>

  <section class="panel share-queue">
   <div class="panel-head"><h2>送信状況</h2><button class="text-button" @click="loadStatus"><RefreshCw :size="14"/>更新</button></div>
   <div class="share-panel-body">
   <dl v-if="status" class="share-counts"><div><dt>送信待ち</dt><dd>{{status.pending}}</dd></div><div><dt>送信済み</dt><dd>{{status.sent}}</dd></div><div><dt>確認が必要</dt><dd :class="{warn:status.blocked}">{{status.blocked}}</dd></div></dl>
   <div v-if="status?.items.length" class="share-queue-list">
    <article v-for="item in status.items" :key="item.eventId"><div><strong>{{display(item.payload.plate)}}</strong><span>{{time(item.payload.observed_at)}} · {{item.state==='sent'?'送信済み':item.state==='blocked'?'自動再送を停止':'再送待ち'}} · {{item.attempts}}回試行</span><small v-if="item.lastError">{{item.lastError}}</small></div><button v-if="item.state==='blocked'" class="secondary compact" @click="retry(item.eventId)"><RotateCcw :size="13"/>再送</button></article>
   </div>
   <p v-else class="plate-empty">送信対象はまだありません。</p>
   </div>
  </section>

  <section class="panel share-upload">
   <div class="panel-head"><h2><Upload :size="18"/>期間を指定してアップロード</h2></div>
   <div class="share-panel-body">
   <div class="plate-toolbar share-range"><label>開始日<input v-model="uploadFrom" type="date"></label><label>終了日<input v-model="uploadTo" type="date"></label><button class="primary" :disabled="uploading||!status?.config.keyConfigured||!uploadFrom||!uploadTo" @click="uploadRange"><Upload :size="14"/>{{uploading?'追加中…':'この期間をアップロード'}}</button></div>
   <p class="hint">端末に保存された期間内の検知をすべて永続キューへ追加します。同じローカル記録は重複追加せず、リアルタイム送信が停止中でもこの手動アップロードは送信されます。</p>
   </div>
  </section>

  <section class="panel share-export">
   <div class="panel-head"><h2><Download :size="18"/>検出記録をエクスポート</h2></div>
   <div class="share-panel-body">
    <div class="share-period" role="radiogroup" aria-label="エクスポート期間">
     <label><input v-model="exportAll" type="radio" name="export-period" :value="false">期間指定</label>
     <label><input v-model="exportAll" type="radio" name="export-period" :value="true">全期間</label>
    </div>
    <div class="plate-toolbar share-range">
     <label>開始日<input v-model="exportFrom" type="date" :max="exportTo" :disabled="exportAll"></label>
     <label>終了日<input v-model="exportTo" type="date" :min="exportFrom" :disabled="exportAll"></label>
     <a v-if="exportURL" class="primary" :href="exportURL" download><Download :size="14"/>{{exportAll?'全期間':'この期間'}}をエクスポート</a>
     <button v-else class="primary" disabled>この期間をエクスポート</button>
    </div>
    <p v-if="!exportURL" class="plate-list-error" role="alert">開始日と終了日を確認し、366日以内の期間を選んでください。</p>
    <fieldset class="share-fields">
     <legend>ZIPに含める情報</legend>
     <label v-for="(label,key) in fields" :key="key"><input v-model="included" type="checkbox" :value="key">{{label}}</label>
    </fieldset>
    <p class="hint">ナンバー・検出日時・検出回数・認識精度は常に保存します。動画本体は含まれません。NumberShareへの送信はありません。</p>
   </div>
  </section>
  <section class="panel share-import">
   <div class="panel-head"><h2><FileInput :size="18"/>検出記録をインポート</h2></div>
   <div class="share-panel-body">
    <div class="share-file">
     <label>NP1CCのエクスポートファイル<input ref="importInput" type="file" accept=".zip,application/zip" :disabled="importing" @change="chooseArchive"></label>
     <button class="primary" :disabled="!importFile||importing" @click="importArchive"><FileInput :size="14"/>{{importing?'取り込み中…':'ZIPをインポート'}}</button>
    </div>
    <p v-if="importFile" class="hint">{{importFile.name}} · {{bytes(importFile.size)}}</p>
    <p class="hint">ZIPは1 GiBまでです。既存の記録は上書きしません。削除済みの記録はZIPに含まれていれば復元します。NumberShareへの送信はありません。</p>
    <p v-if="importResult" role="status" class="banner success">{{importResult}}</p>
    <p v-if="importError" role="alert" class="plate-list-error">{{importError}}</p>
   </div>
  </section>
 </div>
</template>
