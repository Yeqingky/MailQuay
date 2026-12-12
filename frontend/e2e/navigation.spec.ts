import { test, expect } from '@playwright/test';

const globalViews = [
  'All mail',
  'Unread',
  'Sent',
  'Drafts',
  'Trash',
  'Local archive',
  'Task center',
];

test('navigates global views and the task center', async ({ page }) => {
  await page.goto('/');

  const navigation = page.getByRole('navigation', { name: 'Navigation' });
  for (const name of globalViews) {
    await expect(navigation.getByRole('link', { name, exact: true })).toBeVisible();
  }
  await expect(navigation.getByRole('link', { name: 'Marked', exact: true })).toHaveCount(0);
  await expect(page.getByText('No mailbox accounts yet')).toBeVisible();

  await navigation.getByRole('link', { name: 'Task center', exact: true }).click();
  await expect(page).toHaveURL(/\/tasks$/);

  const taskCenter = page.getByRole('dialog', { name: 'Operations' });
  await expect(taskCenter).toBeVisible();
  await expect(taskCenter.getByRole('tab', { name: 'Operations' })).toHaveAttribute(
    'aria-selected',
    'true',
  );
  await expect(page.getByText('No operations are in progress.')).toBeVisible();

  await page.getByRole('tab', { name: 'Errors' }).click();
  await expect(page.getByText('No errors.')).toBeVisible();

  await page.getByRole('tab', { name: 'Logs' }).click();
  await expect(page.getByRole('button', { name: 'Copy logs' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Clear logs' })).toBeVisible();

  await page.keyboard.press('Escape');
  await expect(page).toHaveURL('/');
  await expect(taskCenter).toBeHidden();
});

test('toggles the search panel', async ({ page }) => {
  await page.goto('/');

  const searchButton = page.getByRole('button', { name: 'Search mail' });
  await expect(searchButton).toHaveAttribute('aria-expanded', 'false');

  await searchButton.click();
  await expect(searchButton).toHaveAttribute('aria-expanded', 'true');
  await expect(page.getByRole('search', { name: 'Search mail' })).toBeVisible();
  await expect(page.getByLabel('Search text')).toBeVisible();

  await searchButton.click();
  await expect(searchButton).toHaveAttribute('aria-expanded', 'false');
  await expect(page.getByRole('search', { name: 'Search mail' })).toBeHidden();
});

test('unread keeps opened messages until the next folder visit', async ({ page }) => {
  await page.route('**/api/v1/avatars?*', (route) => route.fulfill({ status: 404 }));
  const mail = (id: string) => ({
    id, subject: id, accountId: 'account', mailboxId: 'inbox',
    from: { name: id, email: 'sender@example.invalid' },
    receivedAt: '2026-10-20T10:00:00Z', unread: true, marked: false,
    size: 100, bodyState: 'cached', hasAttachments: false,
  });
  const read = new Set<string>();
  let visits = 0;
  await page.route('**/api/v1/messages?*', (route) => {
    const url = new URL(route.request().url());
    if (url.searchParams.get('view') !== 'unread') return route.continue();
    visits++;
    const messages = visits === 1 ? [mail('First'), mail('Second')] : [mail('Arrival')];
    return route.fulfill({ json: { messages } });
  });
  await page.route('**/api/v1/messages/*', (route) => {
    const id = new URL(route.request().url()).pathname.split('/').at(-1)!;
    if (route.request().method() === 'PATCH' && route.request().postDataJSON().unread === false) {
      read.add(id);
    }
    return route.fulfill({ json: { ...mail(id), unread: !read.has(id) } });
  });
  await page.route('**/api/v1/messages/*/body', (route) => route.fulfill({ json: { text: 'Body' } }));
  await page.goto('/unread');
  const row = (name: string) => page.getByRole('button', { name: `Open message from ${name}` });
  for (const name of ['First', 'Second']) {
    await row(name).click();
    await expect.poll(() => read.has(name)).toBe(true);
  }
  await expect(row('First')).toBeVisible();
  await expect(row('Second')).toBeVisible();
  expect(visits).toBe(1);
  const navigation = page.getByRole('navigation', { name: 'Navigation' });
  await navigation.getByRole('link', { name: 'All mail' }).click();
  await navigation.getByRole('link', { name: 'Unread' }).click();
  await expect(row('Arrival')).toBeVisible();
  await expect(row('First')).toHaveCount(0);
  await expect(row('Second')).toHaveCount(0);
  expect(visits).toBe(2);
});
