import { test, expect, type Page } from "@playwright/test";

async function openAccountMenu(page: Page): Promise<void> {
  const trigger = page.locator(".account-trigger");
  if (await trigger.getAttribute("aria-expanded") !== "true") await trigger.click();
  const languageTrigger = page.locator('[aria-controls="account-language-menu"]');
  if (await languageTrigger.getAttribute("aria-expanded") !== "true") await languageTrigger.click();
}

async function chinese(page: Page): Promise<void> {
  await openAccountMenu(page);
  await page.getByTestId('lang-zh').click();
  await expect(page.locator('html')).toHaveAttribute('lang', 'zh');
  await expect(page.getByTestId('lang-zh')).toHaveAttribute('aria-pressed', 'true');
}

test.describe("i18n functionality", () => {
  test.beforeEach(async ({ page }) => { await page.goto("/"); });

  test("defaults to readable English", async ({ page }) => {
    await expect(page.locator('h1')).toHaveText('Overview');
    await openAccountMenu(page);
    await expect(page.getByTestId('lang-en')).toHaveAttribute('aria-pressed', 'true');
  });

  test("translates headings, navigation and account actions to Chinese", async ({ page }) => {
    await chinese(page);
    await expect(page.locator('h1')).toHaveText('概览');
    await expect(page.locator('nav')).toContainText('节点');
    await expect(page.locator('nav')).toContainText('进程');
    await expect(page.getByRole('button', { name: '退出登录', exact: true })).toBeVisible();
  });

  test("keeps Chinese across navigation and refresh", async ({ page }) => {
    await chinese(page);
    await page.locator('a[href="/nodes"]').click();
    await expect(page.locator('h1')).toHaveText('节点');
    await page.reload();
    await expect(page.locator('h1')).toHaveText('节点');
    await expect(page.locator('html')).toHaveAttribute('lang', 'zh');
    await page.locator('a[href="/processes"]').click();
    await expect(page.locator('h1')).toHaveText('进程');
  });

  test("uses the latest choice during a delayed language load", async ({ page }) => {
    await page.route('**/locales/zh/*.json', async route => {
      await new Promise(resolve => setTimeout(resolve, 200));
      await route.continue();
    });
    await openAccountMenu(page);
    await page.getByTestId('lang-zh').click();
    await page.getByTestId('lang-en').click();
    await expect(page.locator('.language-switcher')).toHaveAttribute('aria-busy', 'false');
    await expect(page.locator('h1')).toHaveText('Overview');
    await page.reload();
    await expect(page.locator('h1')).toHaveText('Overview');
  });

  test("recovers from a missing Chinese business resource", async ({ page }) => {
    await chinese(page);
    await page.route('**/locales/zh/nodes.json', route => route.fulfill({ status: 503, body: '' }));
    await page.locator('a[href="/nodes"]').click();
    await expect(page.locator('h1')).toHaveText('Nodes');
    await expect(page.getByRole('button', { name: '重试加载翻译' })).toBeVisible();
    await expect(page.locator('body')).not.toContainText('nodes.title');
    await page.unroute('**/locales/zh/nodes.json');
    await page.getByRole('button', { name: '重试加载翻译' }).click();
    await expect(page.locator('h1')).toHaveText('节点');
  });

  test("loads page resources without unrelated business namespaces", async ({ page }) => {
    const requests: string[] = [];
    page.on('request', request => { if (request.url().includes('/locales/')) requests.push(request.url()); });
    await page.locator('a[href="/nodes"]').click();
    await expect(page.locator('h1')).toHaveText('Nodes');
    expect(requests.some(url => url.endsWith('/en/nodes.json'))).toBe(true);
    expect(requests.some(url => /\/(features|backup|replica|roles|updates)\.json/.test(url))).toBe(false);
  });
});
