import { expect, test } from '@playwright/test';

test('preserves edits during autosave, reopens the same draft and sends with the selected account', async ({ page, context }) => {
  await page.goto('/');
  const csrf = (await context.cookies()).find((cookie) => cookie.name === 'mailquay_csrf');
  if (!csrf) throw new Error('Missing CSRF cookie');
  const headers = { 'X-CSRF-Token': csrf.value };
  const ids: string[] = [];
  try {
    for (const name of ['first', 'second']) {
      const response = await page.request.post('/api/v1/accounts', {
        headers,
        data: {
          name, email: `${name}@example.invalid`, username: name, authType: 'password',
          password: crypto.randomUUID(), receiveProtocol: 'imap', imapAddr: '127.0.0.1:1',
          imapSecurity: 'none', smtpAddr: '127.0.0.1:1', smtpSecurity: 'none',
          syncEnabled: false, initialSyncRange: 'all', downloadScope: 'full_no_attachments',
        },
      });
      await expect(response).toBeOK();
      ids.push((await response.json()).id);
    }
    await page.reload();
    let release!: () => void;
    const holdResponse = new Promise<void>((resolve) => { release = resolve; });
    const saved = context.waitForEvent('request', (request) =>
      request.method() === 'POST' && request.url().endsWith('/api/v1/drafts'),
    );
    await context.route('**/api/v1/drafts', async (route) => {
      if (route.request().method() !== 'POST') return route.continue();
      const response = await route.fetch();
      await holdResponse;
      await route.fulfill({ response });
    });
    const opened = page.waitForEvent('popup');
    await page.getByRole('button', { name: 'Compose', exact: true }).click();
    const editor = await opened;
    await expect(editor).toHaveURL(/\/compose$/);
    await editor.getByLabel('To', { exact: true }).fill('recipient@example.invalid');
    await editor.getByLabel('Subject', { exact: true }).fill('Saved draft');
    const body = editor.getByLabel('Message body');
    await body.fill('Initial');
    await saved;
    await body.fill('Latest');
    release();
    await expect(editor.getByText(/Draft saved/)).toBeVisible();
    await expect(body).toHaveText('Latest');
    await page.goto('/drafts');
    await page.getByText('Saved draft', { exact: true }).click();
    expect(context.pages()).toHaveLength(2);
    await expect(body).toHaveText('Latest');
    await editor.getByLabel('Reply-To').fill('custom@example.invalid');
    await editor.getByRole('button', { name: 'Close composer' }).click();
    await expect.poll(() => editor.isClosed()).toBe(true);
    const reopened = page.waitForEvent('popup');
    await page.getByText('Saved draft', { exact: true }).click();
    const draft = await reopened;
    await expect(draft.getByLabel('Message body')).toHaveText('Latest');
    await draft.getByRole('button', { name: 'Choose sender' }).click();
    await draft.getByRole('option', { name: /second@example.invalid/ }).click();
    await draft.keyboard.press('Escape');
    await expect(draft.getByLabel('Reply-To')).toHaveValue('custom@example.invalid');
    await draft.getByRole('button', { name: 'More', exact: true }).click();
    await draft.getByRole('menuitem', { name: 'Schedule send' }).click();
    const dialog = draft.getByRole('dialog', { name: 'Schedule send' });
    await dialog.getByLabel('Date and time').fill('2099-01-01T12:00');
    const sent = draft.waitForResponse('**/api/v1/messages/send');
    await dialog.getByRole('button', { name: 'Schedule', exact: true }).click();
    const response = await sent;
    expect(response.status()).toBe(202);
    const request = response.request().postDataJSON();
    expect(request.accountId).toBe(ids[1]);
    const queue = await page.request.get('/api/v1/outbox');
    const item = (await queue.json()).items.find((row: { draftId: string }) => row.draftId === request.draftId);
    expect(item).toMatchObject({ accountId: ids[1], status: 'scheduled' });
    await expect(await page.request.post(`/api/v1/outbox/${item.id}/cancel`, { headers })).toBeOK();
    await expect(await page.request.delete(`/api/v1/drafts/${request.draftId}`, { headers })).toBeOK();
  } finally {
    for (const id of ids) await page.request.delete(`/api/v1/accounts/${id}`, { headers });
  }
});
