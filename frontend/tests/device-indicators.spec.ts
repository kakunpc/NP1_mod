import {test, expect} from '@playwright/test'

for (const [width, layout] of [[320, 'top'], [390, 'top'], [861, 'top'], [1280, 'top'], [1024, 'side']] as const) {
  test(`device indicators at ${width}px (${layout})`, async ({page}) => {
    await page.setViewportSize({width, height: 844})
    await page.addInitScript(nav => {
      localStorage.setItem('ncc.nav', nav)
      localStorage.setItem('ncc.dashboard', 'detail')
    }, layout)
    const observation = (data: unknown) => ({status:'available', data, observedAt:new Date().toISOString()})
    const summary = {
      recording: observation({writing:true}), modem: observation({rsrp:-95}),
      wifi: observation({wpa_state:'COMPLETED', signalDBm:-58}), hotspot: observation({enabled:true})
    }
    await page.route('**/api/v1/**', route => {
      const path = new URL(route.request().url()).pathname
      if (path.endsWith('/events')) return route.fulfill({contentType:'text/event-stream', body:':noop\n\n'})
      return route.fulfill({json: path.endsWith('/system/summary') ? summary :
        path.endsWith('/auth/session') ? {csrf:'test'} : path.endsWith('/settings') ?
        {theme:'system',locale:'ja',favorites:[],revision:1} : {}})
    })
    await page.goto('/#wifi')
    const icons = page.getByRole('group', {name:'録画と無線の状態'})
    for (const name of ['録画中','LTE RSRP -95 dBm','Wi-Fi RSSI -58 dBm','AP稼働中']) {
      await expect(icons.getByRole('img', {name, exact:true})).toBeInViewport({ratio:1})
    }
    await expect(page.getByRole('button', {name:'状態を更新', exact:true})).toBeInViewport()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await page.goto('/#system/settings')
    const toggle = page.getByRole('switch', {name:'録画・LTE・Wi-Fi・APのアイコンを表示'})
    await expect(toggle).toBeChecked()
    await toggle.uncheck()
    await expect(icons).toHaveCount(0)
    await page.reload()
    await expect(toggle).not.toBeChecked()
    await expect(icons).toHaveCount(0)
    await toggle.check()
    await expect(icons).toBeVisible()
    await page.goto('/#wifi')
    if (width === 1280) {
      summary.wifi = observation({wpa_state:'DISCONNECTED', signalDBm:-58})
      summary.hotspot = observation({enabled:false})
      summary.modem = observation({})
      summary.recording = observation({writing:false})
      await page.reload()
      for (const name of ['録画停止中','LTE電波強度未取得','Wi-Fi未接続','AP停止中']) {
        await expect(icons.getByRole('img', {name, exact:true})).toBeVisible()
      }
    }
  })
}
