import { expect, test } from "@playwright/test";
import { e2eUser, e2ePassword, loginAs, loginAdmin } from "./helpers";
import { create, toBinary } from '@bufbuild/protobuf';
import { ErrorInfoSchema } from '../src/gen/procmesh/v1/errors_pb';

test.describe.configure({ mode: "serial" });

test("wrong password shows localized invalid credentials", async ({ page }) => {
  await loginAs(page, e2eUser(), "wrong-password");
  await expect(page.getByRole("alert")).toHaveText("Invalid username or password");
  await expect(page).toHaveURL(/\/login/);
});

test("open / redirects to login then Overview Workload", async ({ page }) => {
  await loginAdmin(page);
  await expect(page.getByRole("heading", { name: "Overview" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Workload" })).toBeVisible();
});


test("login language switches before authentication and survives login and refresh", async ({ page }) => {
  await page.goto('/login');
  await page.getByRole('button', { name: '简体中文', exact: true }).click();
  await expect(page.getByLabel('用户名', { exact: true })).toBeVisible();
  await expect(page.getByLabel('密码', { exact: true })).toBeVisible();
  await page.getByLabel('用户名', { exact: true }).fill(e2eUser());
  await page.getByLabel('密码', { exact: true }).fill(e2ePassword());
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await expect(page.locator('h1')).toHaveText('概览');
  await page.reload();
  await expect(page.locator('h1')).toHaveText('概览');
  await page.locator('a[href="/nodes"]').click();
  await expect(page.locator('h1')).toHaveText('节点');
});

test("login stays usable when all locale requests fail and can retry", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 });
  await page.addInitScript(() => localStorage.setItem('procmesh_language', 'zh'));
  await page.route('**/locales/**', route => route.fulfill({ status: 404, body: '' }));
  await page.goto('/login');
  await expect(page.getByLabel('Username', { exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Sign in', exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Retry translations' })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  await page.unroute('**/locales/**');
  await page.getByRole('button', { name: 'Retry translations' }).click();
  await expect(page.getByLabel('用户名', { exact: true })).toBeVisible();
  await expect(page.locator('html')).toHaveAttribute('lang', 'zh');
});

test('a protobuf error without parameters shows a complete Chinese message', async ({ page }) => {
  await page.route('**/procmesh.v1.AuthService/Login', route => route.fulfill({
    status: 409, contentType: 'application/json',
    body: JSON.stringify({
      code: 'failed_precondition', message: 'CONFLICT: diagnostic',
      details: [{
        type: 'procmesh.v1.ErrorInfo',
        value: Buffer.from(toBinary(ErrorInfoSchema, create(ErrorInfoSchema, { code: 'CONFLICT' }))).toString('base64'),
      }],
    }),
  }));
  await page.goto('/login');
  await page.getByRole('button', { name: '简体中文', exact: true }).click();
  await page.getByLabel('用户名', { exact: true }).fill(e2eUser());
  await page.getByLabel('密码', { exact: true }).fill('wrong-password');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await expect(page.getByRole('alert')).toHaveText('配置冲突，请刷新配置后重试');
  await expect(page.getByRole('alert')).not.toContainText('{{');
});
