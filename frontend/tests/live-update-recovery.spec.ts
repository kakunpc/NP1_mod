import {expect,test,type Page} from '@playwright/test'

const url=process.env.NCC_UI_REVIEW_URL
const time=Date.parse('2026-11-11T08:00:00Z')
type ResponseMode='online'|'offline'|'waiting'

async function open(page:Page,initialMode:ResponseMode='online'){
 const state={carrier:'Fixture Carrier',monthRX:'3000000000',summary:initialMode,traffic:initialMode,session:initialMode,sessionReads:0}
 await page.clock.install({time:new Date(time)})
 await page.clock.pauseAt(new Date(time))
 await page.addInitScript(()=>{
  class FixtureEventSource extends EventTarget {
   static current:FixtureEventSource
   static connections=0
   onerror?:()=>void
   constructor(){super();FixtureEventSource.current=this;FixtureEventSource.connections++}
   close(){}
   static disconnect(){FixtureEventSource.current.onerror?.()}
   static refresh(){FixtureEventSource.current.dispatchEvent(new Event('refresh'))}
  }
  Object.defineProperty(window,'EventSource',{value:FixtureEventSource})
 })
 await page.route('**/api/v1/**',async route=>{
  const path=new URL(route.request().url()).pathname
  const observedAt=new Date(time).toISOString()
  const observe=(data:unknown)=>({status:'available',data,observedAt,source:'synthetic',refreshSeconds:2,verified:false})
  if(path.endsWith('/auth/session')){
   state.sessionReads++
   if(state.session==='offline')return route.abort()
   return route.fulfill({json:{csrf:'fixture-session'}})
  }
  if(path.endsWith('/system/summary')){
   if(state.summary==='offline')return route.abort()
   if(state.summary==='waiting')return
   return route.fulfill({json:{modem:observe({carrier:state.carrier,registered:true})}})
  }
  if(path.endsWith('/traffic/usage')){
   if(state.traffic==='offline')return route.abort()
   if(state.traffic==='waiting')return
   const cellular={status:'available',monthRX:state.monthRX,monthTX:'1000000000'}
   const sampledAt=await page.evaluate(()=>new Date().toISOString())
   return route.fulfill({json:observe({networks:{cellular},sampledAt})})
  }
  if(path.endsWith('/settings'))return route.fulfill({json:{revision:1,theme:'light',locale:'ja',favorites:[]}})
  return route.fulfill({json:{}})
 })
 await page.goto(url!+'#internet')
 await expect(page.getByRole('heading',{name:'通信量・月間上限'})).toBeVisible()
 return state
}

test.describe('live updates recover in the open tab',()=>{
 test.skip(!url,'Set NCC_UI_REVIEW_URL to the local Vite UI.')

 test('silent events fall back to summary reads and reopen with a renewed session',async({page})=>{
  const state=await open(page)
  await expect(page.getByRole('heading',{name:'Fixture Carrier'})).toBeVisible()
  expect(state.sessionReads).toBe(1)
  state.carrier='Fallback Carrier'
  await page.clock.runFor(15000)
  await expect(page.getByRole('heading',{name:'Fallback Carrier'})).toBeVisible()
  await page.clock.runFor(12000)
  await expect.poll(()=>page.evaluate(()=>(EventSource as unknown as {connections:number}).connections)).toBe(2)
  expect(state.sessionReads).toBe(2)
  state.carrier='Reconnected Carrier'
  await page.evaluate(()=>(EventSource as unknown as {refresh:()=>void}).refresh())
  await expect(page.getByRole('heading',{name:'Reconnected Carrier'})).toBeVisible()
 })

 test('network failures clear when connectivity returns without reloading the page',async({page})=>{
  const state=await open(page)
  const usage=page.locator('.cellular-usage-foot')
  await expect(usage).toContainText('最終更新')
  state.session='offline'
  state.summary='offline'
  state.traffic='offline'
  await page.evaluate(()=>{
   const stream=EventSource as unknown as {refresh:()=>void;disconnect:()=>void}
   stream.refresh()
   stream.disconnect()
  })
  await page.clock.runFor(2000)
  await expect(page.locator('.sidebar-status')).toContainText('実機との接続を確認中')
  await expect(usage).toContainText('更新が止まっています')
  await expect(page.getByText('Failed to fetch')).toHaveCount(0)

  state.session='online'
  state.summary='online'
  state.traffic='online'
  state.carrier='Online Carrier'
  await page.evaluate(()=>window.dispatchEvent(new Event('online')))
  await expect(page.getByRole('heading',{name:'Online Carrier'})).toBeVisible()
  await expect(page.locator('.sidebar-status')).toContainText('実機データ受信中')
  await expect(usage).toContainText('最終更新')
  await expect.poll(()=>state.sessionReads).toBe(3)
 })

 test('online replaces stalled reads and an apparently open event stream immediately',async({page})=>{
  const state=await open(page)
  await expect(page.getByRole('heading',{name:'Fixture Carrier'})).toBeVisible()
  await expect(page.locator('.cellular-usage-month')).toContainText('4 GB')
  state.summary='waiting'
  state.traffic='waiting'
  await Promise.all([
   page.waitForRequest('**/api/v1/system/summary'),
   page.waitForRequest('**/api/v1/traffic/usage'),
   page.evaluate(()=>window.dispatchEvent(new Event('pageshow'))),
  ])
  state.summary='online'
  state.traffic='online'
  state.carrier='New Network'
  state.monthRX='6000000000'
  await page.evaluate(()=>window.dispatchEvent(new Event('online')))
  await expect(page.getByRole('heading',{name:'New Network'})).toBeVisible()
  await expect(page.locator('.cellular-usage-month')).toContainText('7 GB')
  await expect.poll(()=>state.sessionReads).toBe(2)
 })
 test('a stalled request releases both live reads after their deadline',async({page})=>{
  const state=await open(page)
  const usage=page.locator('.cellular-usage-foot')
  await expect(usage).toContainText('最終更新')
  await expect(page.getByRole('heading',{name:'Fixture Carrier'})).toBeVisible()
  await expect(page.locator('.cellular-usage-month')).toContainText('4 GB')
  state.summary='waiting'
  state.traffic='waiting'
  await Promise.all([
   page.waitForRequest('**/api/v1/system/summary'),
   page.waitForRequest('**/api/v1/traffic/usage'),
   page.evaluate(()=>window.dispatchEvent(new Event('pageshow'))),
  ])
  await page.clock.runFor(8050)
  await expect(usage).toContainText('更新が止まっています')
  await expect(page.locator('.sidebar-status')).toContainText('実機との接続を確認中')

  state.summary='online'
  state.traffic='online'
  state.carrier='Resumed Carrier'
  await page.evaluate(()=>{
   Object.defineProperty(document,'hidden',{configurable:true,value:true})
   document.dispatchEvent(new Event('visibilitychange'))
   Reflect.deleteProperty(document,'hidden')
   document.dispatchEvent(new Event('visibilitychange'))
  })
  await expect(page.getByRole('heading',{name:'Resumed Carrier'})).toBeVisible()
  await expect(usage).toContainText('最終更新')
 })

 test('opening while the device is unavailable still starts automatic recovery',async({page})=>{
  const state=await open(page,'offline')
  await expect(page.locator('.sidebar-status')).toContainText('実機との接続を確認中')
  state.session='online'
  state.summary='online'
  state.traffic='online'
  await page.clock.runFor(15000)
  await expect(page.getByRole('heading',{name:'Fixture Carrier'})).toBeVisible()
  await expect(page.locator('.cellular-usage-foot')).toContainText('最終更新')
  await expect.poll(()=>page.evaluate(()=>(EventSource as unknown as {connections:number}).connections)).toBe(1)
 })

 test('the top-bar refresh replaces stalled requests and updates the current page',async({page})=>{
  const state=await open(page)
  await page.getByRole('button',{name:'メニューを上部に表示'}).click()
  const refresh=page.locator('.topnav').getByRole('button',{name:'状態を更新',exact:true})
  await expect(page.locator('.cellular-usage-month')).toContainText('4 GB')
  const limit=page.getByRole('textbox',{name:'4Gの月間上限'})
  await limit.fill('20.5')

  state.summary='waiting'
  state.traffic='waiting'
  await Promise.all([
   page.waitForRequest('**/api/v1/system/summary'),
   page.waitForRequest('**/api/v1/traffic/usage'),
   page.evaluate(()=>{
    const stream=EventSource as unknown as {disconnect:()=>void}
    window.dispatchEvent(new Event('pageshow'))
    stream.disconnect()
   }),
  ])
  state.summary='online'
  state.traffic='online'
  state.carrier='Refreshed Carrier'
  state.monthRX='6000000000'
  await refresh.click()
  await expect(page.getByRole('heading',{name:'Refreshed Carrier'})).toBeVisible()
  await expect(page.locator('.cellular-usage-month')).toContainText('7 GB')
  await expect(page.getByText('本体の状態を更新しました',{exact:true})).toBeVisible()
  await expect.poll(()=>state.sessionReads).toBe(2)
  await expect(limit).toHaveValue('20.5')
 })
})
