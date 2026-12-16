import { expect, test } from '@playwright/test'

const reviewURL = process.env.NCC_UI_REVIEW_URL

test('NP1CC update options and immediate apply are separate from stock OTA controls', async ({ page }) => {
  test.skip(!reviewURL, 'Set NCC_UI_REVIEW_URL to an isolated static UI server.')
  const saved = { current: '0.5.0', settings: { mode: 'check', allow4G: false } }
  const writes: { path: string; method: string; body: unknown }[] = []
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path.includes('/np1cc-update')) {
      if (request.method() !== 'GET') writes.push({ path, method: request.method(), body: request.postDataJSON() })
      if (request.method() === 'PUT') saved.settings = request.postDataJSON()
      if (path.endsWith('/apply')) return route.fulfill({ status: 202, json: { ...saved, phase: 'applying' } })
      if (path.endsWith('/check')) return route.fulfill({ status: 202, json: { ...saved, latest: { version: '0.5.1' } } })
      return route.fulfill({ json: saved })
    }
    if (path.endsWith('/events')) return route.fulfill({ contentType: 'text/event-stream', body: ': fixture\n\n' })
    if (path.endsWith('/auth/session')) return route.fulfill({ json: { csrf: 'test-fixture' } })
    if (path.endsWith('/settings')) return route.fulfill({ json: { revision: 1, theme: 'system', locale: 'ja', favorites: [] } })
    if (path.endsWith('/capabilities')) return route.fulfill({ json: [] })
    return route.fulfill({ json: {} })
  })

  await page.goto(`${reviewURL}/#system/settings`)
  await expect(page.getByRole('heading', { name: '純正ソフトウェアの更新抑止', exact: true })).toBeVisible()
  const update = page.getByRole('region', { name: 'NP1 Control Center の更新' })
  const mode = update.getByLabel('自動更新モード')
  const transport = update.getByLabel('更新に使う回線')
  await expect(mode.locator('option')).toHaveCount(4)
  await expect(transport.locator('option')).toHaveCount(2)
  await expect(mode).toHaveValue('check')
  await mode.selectOption('next-boot')
  await transport.selectOption({ label: 'Wi-Fi と 4G を許可' })
  await update.getByRole('button', { name: '更新設定を保存' }).click()
  await expect.poll(() => writes[0]?.body).toEqual({ mode: 'next-boot', allow4G: true })
  await update.getByRole('button', { name: '更新を確認' }).click()
  await expect(update.getByText('候補 v0.5.1')).toBeVisible()
  await update.getByRole('button', { name: '即時更新を実行' }).click()
  await update.getByRole('button', { name: 'キャンセル' }).click()
  expect(writes).toHaveLength(2)
  await update.getByRole('button', { name: '即時更新を実行' }).click()
  await update.getByRole('button', { name: '更新を開始' }).click()
  await expect(update.getByRole('status')).toHaveText('更新を適用中')
  expect(writes.map(entry => entry.path)).toEqual([
    '/api/v1/system/np1cc-update', '/api/v1/system/np1cc-update/check', '/api/v1/system/np1cc-update/apply',
  ])
})

test('update notice remembers each dismissal and the picker applies only the selected release', async ({ page }) => {
  test.skip(!reviewURL, 'Set NCC_UI_REVIEW_URL to an isolated static UI server.')
  const older = { version: '0.8.5', notes: 'Fixture notes for 0.8.5' }
  const newer = { version: '0.8.6', notes: 'Fixture notes for 0.8.6' }
  const settings = { mode: 'check', allow4G: false }
  let releases = [older]
  const applied: unknown[] = []
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path.endsWith('/np1cc-update/apply')) {
      applied.push(request.postDataJSON())
      return route.fulfill({ status: 202, json: { current: '0.8.2', settings, phase: 'applying', candidates: releases } })
    }
    if (path.endsWith('/np1cc-update')) return route.fulfill({ json: { current: '0.8.2', settings, latest: releases[0], candidates: releases } })
    if (path.endsWith('/events')) return route.fulfill({ contentType: 'text/event-stream', body: ': fixture\n\n' })
    if (path.endsWith('/auth/session')) return route.fulfill({ json: { csrf: 'fixture' } })
    if (path.endsWith('/settings')) return route.fulfill({ json: { revision: 1, theme: 'light', locale: 'ja', favorites: [] } })
    return route.fulfill({ json: {} })
  })

  await page.goto(`${reviewURL}/#system/routing`)
  const notice = page.getByRole('complementary', { name: 'NP1CC 更新通知' })
  await expect(notice.getByRole('status')).toHaveText('NP1CC v0.8.5 が利用できます')
  await notice.getByRole('button', { name: '更新通知を閉じる' }).click()
  await Promise.all([
    page.waitForResponse('**/api/v1/system/np1cc-update'),
    page.reload(),
  ])
  await expect(notice).toHaveCount(0)
  releases = [newer, older]
  await page.evaluate(() => window.dispatchEvent(new Event('online')))
  await expect(notice.getByRole('status')).toHaveText('NP1CC v0.8.6 が利用できます')
  await notice.getByRole('button', { name: '更新内容' }).click()

  const panel = page.getByRole('region', { name: 'NP1 Control Center の更新' })
  const selector = panel.getByLabel('更新するバージョン')
  await expect(selector).toHaveValue('0.8.6')
  await panel.getByText('変更内容', { exact: true }).click()
  await expect(panel.getByText(newer.notes)).toBeVisible()
  await selector.selectOption('0.8.5')
  await expect(panel.getByText(older.notes)).toBeVisible()
  await expect(panel.getByText(newer.notes)).toHaveCount(0)
  await panel.getByRole('button', { name: '即時更新を実行' }).click()
  await expect(panel.getByText('v0.8.5 に更新します。', { exact: false })).toBeVisible()
  await panel.getByRole('button', { name: '更新を開始' }).click()
  await expect.poll(() => applied).toEqual([{ version: '0.8.5' }])
})

test('a space failure ends the busy state and shows the required space', async ({ page }) => {
  test.skip(!reviewURL, 'Set NCC_UI_REVIEW_URL to an isolated static UI server.')
  let failed = false
  const message = '更新失敗：内部ストレージの空き容量が不足しています（必要 80 MiB、空き 64 MiB、不足 16 MiB）。空き容量を確保してください。'
  await page.route('**/api/v1/**', async route => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith('/np1cc-update')) {
      const state = failed ? { result: 'error', message } : { phase: 'applying' }
      return route.fulfill({ json: { current: '0.8.6', settings: { mode: 'check', allow4G: false }, ...state } })
    }
    if (path.endsWith('/events')) return route.fulfill({ contentType: 'text/event-stream', body: ': fixture\n\n' })
    if (path.endsWith('/auth/session')) return route.fulfill({ json: { csrf: 'fixture' } })
    if (path.endsWith('/settings')) return route.fulfill({ json: { revision: 1, theme: 'light', locale: 'ja', favorites: [] } })
    if (path.endsWith('/capabilities')) return route.fulfill({ json: [] })
    return route.fulfill({ json: {} })
  })
  await page.goto(`${reviewURL}/#system/settings`)
  const panel = page.getByRole('region', { name: 'NP1 Control Center の更新' })
  const check = panel.getByRole('button', { name: '更新を確認' })
  await expect(check).toBeDisabled()
  failed = true
  await expect(panel.getByRole('alert')).toHaveText(message, { timeout: 10000 })
  await expect(check).toBeEnabled()
  await expect(panel.getByText('更新を適用中')).toHaveCount(0)
})

test('update shows stage progress, transfer speed, ETA and reconnects without stale estimates', async ({ page }) => {
  test.skip(!reviewURL, 'Set NCC_UI_REVIEW_URL to an isolated static UI server.')
  await page.setViewportSize({ width: 375, height: 800 })
  const mib = 1024 * 1024
  let step = 'download'
  await page.route('**/api/v1/**', async route => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith('/np1cc-update')) {
      const common = { current: '1.0.0', settings: { mode: 'check', allow4G: false } }
      if (step === 'offline') return route.abort()
      if (step === 'done') return route.fulfill({ json: { ...common, result: 'updated', durationSeconds: 190, message: '配備一式の更新を適用しました' } })
      const progress = step === 'download'
        ? { stage: 'archive', done: 32 * mib, total: 128 * mib, unit: 'bytes', bytesPerSecond: mib, remainingSeconds: 96, estimatedRemainingSeconds: 176, storage: 'sd', elapsedSeconds: 37 }
        : step === 'health' ? { stage: 'health', done: 0, total: 0, elapsedSeconds: 171 }
        : { stage: 'installing', done: 42, total: 60, unit: 'files', elapsedSeconds: 155 }
      return route.fulfill({ json: { ...common, phase: 'applying', progress } })
    }
    if (path.endsWith('/events')) return route.fulfill({ contentType: 'text/event-stream', body: ': fixture\n\n' })
    if (path.endsWith('/auth/session')) return route.fulfill({ json: { csrf: 'fixture' } })
    if (path.endsWith('/settings')) return route.fulfill({ json: { revision: 1, theme: 'dark', locale: 'ja', favorites: [] } })
    if (path.endsWith('/capabilities')) return route.fulfill({ json: [] })
    return route.fulfill({ json: {} })
  })
  await page.goto(`${reviewURL}/#system/settings`)
  const panel = page.getByRole('region', { name: 'NP1 Control Center の更新' })
  const bar = panel.getByRole('progressbar')
  await expect(bar).toHaveAccessibleName('配備一式をダウンロード中')
  await expect(bar).toHaveAttribute('value', '25')
  await expect(panel.getByText('32.0 MiB / 128 MiB')).toBeVisible()
  await expect(panel.getByText('1.0 MiB/秒')).toBeVisible()
  await expect(panel.locator('.metrics').getByText('SDカード', { exact: true })).toBeVisible()
  await expect(panel.getByText('この工程の残り 約1分36秒')).toBeVisible()
  await expect(panel.getByText('更新完了まで 約2分56秒')).toBeVisible()
  await expect(panel.getByText('経過 37秒')).toBeVisible()
  expect(await panel.locator('.update-progress').evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)
  step = 'offline'
  await expect(panel.getByRole('status')).toHaveText('管理画面の再接続を待っています', { timeout: 10000 })
  await expect(panel.getByText('この工程の残り', { exact: false })).toHaveCount(0)
  await expect(panel.getByText(/更新完了まで/)).toHaveCount(0)
  step = 'files'
  await expect(bar).toHaveAttribute('value', '70', { timeout: 10000 })
  await expect(panel.getByText('42 / 60 件')).toBeVisible()
  step = 'health'
  await expect(bar).toHaveAccessibleName('更新後の動作を確認中', { timeout: 10000 })
  await expect(bar).not.toHaveAttribute('value', /./)
  step = 'done'
  await expect(panel.getByRole('status')).toContainText('所要時間 3分10秒', { timeout: 10000 })
  await expect(bar).toHaveCount(0)
})
