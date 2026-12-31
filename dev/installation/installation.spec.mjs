import { test, expect } from '@playwright/test';
import { crc32, deflateSync } from 'node:zlib';

// The two tests belong together: the second one runs after the containers were
// replaced, and expects to find what the first one left behind.
const account = { name: 'Test Person', username: 'test.person', password: 'only for this empty gallery' };

function pngChunk(type, data) {
  const body = Buffer.concat([Buffer.from(type, 'latin1'), data]);
  const length = Buffer.alloc(4);
  length.writeUInt32BE(data.length);
  const checksum = Buffer.alloc(4);
  checksum.writeUInt32BE(crc32(body));
  return Buffer.concat([length, body, checksum]);
}

function photo(width, height) {
  const rows = Buffer.alloc((width * 3 + 1) * height);
  for (let y = 0; y < height; y += 1) {
    for (let x = 0; x < width; x += 1) {
      const at = y * (width * 3 + 1) + 1 + x * 3;
      rows[at] = Math.round((x / width) * 255);
      rows[at + 1] = Math.round((y / height) * 255);
      rows[at + 2] = 140;
    }
  }
  const header = Buffer.alloc(13);
  header.writeUInt32BE(width, 0);
  header.writeUInt32BE(height, 4);
  header.set([8, 2, 0, 0, 0], 8);
  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    pngChunk('IHDR', header),
    pngChunk('IDAT', deflateSync(rows)),
    pngChunk('IEND', Buffer.alloc(0)),
  ]);
}

async function expectPhoto(page) {
  const photos = page.locator('.tile a');
  await expect(photos).toHaveCount(1);
  await expect
    .poll(() => photos.locator('img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0)), { timeout: 90_000 })
    .toBe(true);
}

test('a new gallery takes an account, a library and a first photo', async ({ page }) => {
  await page.goto('/');
  await expect(page.getByRole('heading', { name: 'Set up your gallery' })).toBeVisible();
  await page.getByLabel('Your name').fill(account.name);
  await page.getByLabel('Username').fill(account.username);
  await page.getByLabel('Password', { exact: true }).fill(account.password);
  await page.getByLabel('Repeat the password').fill(account.password);
  await page.getByRole('button', { name: 'Create account' }).click();

  await expect(page.getByRole('heading', { name: 'Name your library' })).toBeVisible();
  await page.getByLabel('Name of the library').fill('Family photos');
  await page.getByRole('button', { name: 'Create library' }).click();

  // From here the setup leads on, without a look at the settings.
  await expect(page.getByRole('heading', { name: 'Where are your photos?' })).toBeVisible();
  await page.getByRole('button', { name: /^In a folder on this server/ }).click();
  await page.getByLabel('Folder on the server').fill('/home/me/Pictures');
  await expect(page.getByText("target: '/photos/Pictures'")).toBeVisible();
  await page.getByRole('button', { name: /^On the device in front of you/ }).click();
  await page.getByRole('button', { name: 'Choose photos', exact: true }).click();
  await page.getByRole('dialog').locator('input[type=file]').setInputFiles({ name: 'first-photo.png', mimeType: 'image/png', buffer: photo(1600, 1067) });
  await expect(page.getByRole('status').filter({ hasText: '1 photo uploaded' })).toBeVisible({ timeout: 90_000 });
  await page.getByRole('link', { name: 'Go on', exact: true }).click();

  await expect(page.getByRole('heading', { name: 'How should your photos look?' })).toBeVisible();
  await page.getByRole('radio', { name: /^Finest/ }).check();
  await page.getByRole('button', { name: 'Go on', exact: true }).click();

  await expect(page.getByRole('heading', { name: 'What else should the gallery do?' })).toBeVisible();
  await page.getByRole('checkbox', { name: /^Find people/ }).check();
  await page.getByRole('button', { name: 'Show my photos', exact: true }).click();
  await expectPhoto(page);
});

async function signIn(page) {
  await page.goto('/');
  await page.getByLabel('Username', { exact: true }).fill(account.username);
  await page.getByLabel('Password', { exact: true }).fill(process.env.GALLERY_PASSWORD ?? account.password);
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
}

test('the account and the photo survive new containers', async ({ page }) => {
  await signIn(page);
  await expectPhoto(page);
});

test('the gallery also works through a proxy with HTTPS', async ({ page, context }) => {
  await signIn(page);
  await expectPhoto(page);
  const cookies = await context.cookies();
  expect(cookies.length).toBeGreaterThan(0);
  expect(cookies.filter(({ secure }) => !secure)).toEqual([]);

  await page.getByRole('button', { name: 'Upload', exact: true }).first().click();
  await page.getByRole('dialog').locator('input[type=file]').setInputFiles({ name: 'second-photo.png', mimeType: 'image/png', buffer: photo(1200, 900) });
  await expect(page.getByRole('status').filter({ hasText: '1 photo uploaded' })).toBeVisible({ timeout: 90_000 });
  await expect(page.locator('.tile a')).toHaveCount(2);
});
