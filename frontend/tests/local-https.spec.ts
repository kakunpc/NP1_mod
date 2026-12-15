import { test, expect } from '@playwright/test'

const url = process.env.NCC_UI_REVIEW_URL
test('one root covers every management address and stays trusted after address changes', async ({ page }) => {
  test.skip(!url, 'Requires local UI')
  await page.setViewportSize({ width: 360, height: 800 })
  let ips = ['192.0.2.1','198.51.100.1']
  const names = ['device.example.ts.net', 'device']
  let sha256 = ''
  let expires = new Date(Date.now()+86400000).toISOString()
  const changes: unknown[] = []
  await page.route('**/api/v1/**', async request => {
    const path = new URL(request.request().url()).pathname
    if (path.endsWith('/settings/https')) {
      if (request.request().method() === 'PUT') {
        const body = request.request().postDataJSON()
        changes.push(body)
        sha256 = body.enabled ? String(changes.length).repeat(64) : ''
      }
      return request.fulfill({ json: { sha256, expires, ...(sha256 ? { ips, names, serverExpires: expires } : {}) } })
    }
    if (path.endsWith('/events')) return request.fulfill({contentType:'text/event-stream',body:': fixture\n\n'})
    if (path.endsWith('/settings')) return request.fulfill({json:{revision:1,theme:'light',locale:'ja',favorites:[]}})
    if (path.endsWith('/auth/session')) return request.fulfill({ json: { csrf: 'fixture' } })
    return request.fulfill({ json: {} })
  })
  await page.goto(url! + '#system/settings')
  const panel = page.locator('.local-https')
  const create = panel.getByText('このNP1のルート証明書を作成')
  await expect(panel).toContainText('このNP1のHTTPS証明書')
  expect(changes).toEqual([])
  await create.click()
  await expect(panel.getByText('ルート証明書を取得')).toHaveAttribute('href','/api/v1/settings/https/root.cer?sha256='+'1'.repeat(64))
  for (const host of [...ips, ...names]) await expect(panel).toContainText(host)
  ips = ['203.0.113.1']
  await panel.getByRole('button',{name:'証明書を再確認'}).click()
  await expect(panel).toContainText(ips[0])
  await expect(panel).not.toContainText('192.0.2.1')
  await expect(panel).toContainText('1'.repeat(64))
  expect(changes).toHaveLength(1)
  expect(await panel.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)
  await panel.getByText('作り直す').click()
  await panel.getByText('キャンセル').click()
  expect(changes).toHaveLength(1)
  await panel.getByText('作り直す').click()
  await panel.getByText('証明書を再作成').click()
  await expect(panel).toContainText('2'.repeat(64))
  expires = new Date(0).toISOString()
  await panel.getByRole('button',{name:'証明書を再確認'}).click()
  await expect(panel.getByRole('alert')).toContainText('有効期限が切れました')
  await expect(panel.getByText('ルート証明書を取得')).toHaveCount(0)
  await panel.getByText('利用を停止').click()
  await panel.getByText('停止する').click()
  await expect(create).toBeVisible()
  expect(changes).toEqual([
    { enabled:true, expectedSHA256:'' },
    { enabled:true, expectedSHA256:'1'.repeat(64) },
    { enabled:false, expectedSHA256:'2'.repeat(64) },
  ])
})
