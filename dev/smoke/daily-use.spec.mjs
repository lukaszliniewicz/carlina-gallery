import { test, expect } from '@playwright/test';
import { readFileSync } from 'node:fs';

const passwordFile = new URL('../../var/dev/secrets/admin.password', import.meta.url);
const fixtureFile = new URL('../../var/dev/fixtures/dev-pattern-01.png', import.meta.url);
const fixture = 'dev-pattern-01.png';

/** Lets a request for photos find only those with this text in their names. */
function onlyNamed(url, name) {
  const selection = url.searchParams.get('selection');
  url.searchParams.set('selection', JSON.stringify({ all: [{ name }, ...(selection ? [JSON.parse(selection)] : [])] }));
}

async function signIn(page) {
  // Keep repeatable smoke journeys on generated photos even when an authorized
  // private source shares this development library. More specific routes can override.
  await page.route('**/api/v1/photos?*', async route => {
    const url = new URL(route.request().url());
    onlyNamed(url, 'dev-');
    await route.fallback({ url: url.href });
  });
  const response = await page.goto('/');
  expect(response?.status()).toBe(200);
  await page.getByLabel('Username', { exact: true }).fill('dev.admin');
  // Avoid printing a generated password in Playwright's failed fill call log.
  try {
    await page.getByLabel('Password', { exact: true }).fill(readFileSync(passwordFile, 'utf8').trim());
  } catch {
    throw new Error('Could not fill the generated test password.');
  }
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
}

async function revealPhoto(page, filename) {
  const photo = page.getByRole('button', { name: `Open ${filename}`, exact: true });
  // More uploads can move an old fixture outside Timeline's mounted window.
  // Scroll the actual viewport instead of assuming all loaded cards are in DOM.
  await expect(async () => {
    if (!(await photo.isVisible())) {
      await page.mouse.move(page.viewportSize().width * .75, page.viewportSize().height * .6);
      await page.mouse.wheel(0, page.viewportSize().height * .7);
    }
    await expect(photo).toBeVisible({ timeout: 500 });
  }).toPass({ intervals: [100], timeout: 12_000 });
  await photo.scrollIntoViewIfNeeded();
  return photo;
}

test('login, rendered previews, preference, trash and restore', async ({ page }, testInfo) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  page.on('console', message => { if (message.type() === 'error') errors.push({ message: message.text(), path: message.location().url ? new URL(message.location().url).pathname : '' }); });
  const started = Date.now();
  await signIn(page);
  const firstCard = page.locator('.timeline-virtual-card').first();
  await expect(firstCard).toBeVisible();
  expect((await firstCard.boundingBox()).y).toBeLessThan(page.viewportSize().height / 2);
  const open = page.getByRole('button', { name: `Open ${fixture}`, exact: true });
  await revealPhoto(page, fixture);
  await open.scrollIntoViewIfNeeded();
  await expect.poll(() => open.locator('img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  const displayOptions = page.getByRole('button', { name: 'Gallery display options', exact: true });
  await displayOptions.click();
  await expect(page.getByRole('region', { name: 'Gallery display options', exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('region', { name: 'Gallery display options', exact: true })).toBeHidden();
  const select = page.getByRole('button', { name: 'Select photographs', exact: true });
  await select.click();
  await expect(select).toHaveAttribute('aria-pressed', 'true');
  await expect(page.getByRole('button', { name: 'Clear selection', exact: true })).toBeVisible();
  await select.click();
  await expect(page.getByRole('button', { name: 'Clear selection', exact: true })).toBeHidden();
  await page.evaluate(() => window.scrollTo(0, 0));
  await page.screenshot({ path: testInfo.outputPath('timeline.png') });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
  await (await revealPhoto(page, fixture)).click();
  const review = page.getByRole('dialog', { name: fixture, exact: true });
  await expect(review).toBeVisible();
  const reviewBox = await review.boundingBox();
  expect(reviewBox.x).toBe(0);
  expect(reviewBox.y).toBe(0);
  expect(reviewBox.width).toBe(page.viewportSize().width);
  expect(reviewBox.height).toBe(page.viewportSize().height);
  const image = review.getByRole('group', { name: 'Photograph preview', exact: true }).locator('img');
  await expect.poll(() => image.evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  await expect.poll(async () => {
    const box = await image.first().boundingBox();
    return box !== null && box.height >= 200 && box.y >= 0 && box.y + box.height <= page.viewportSize().height;
  }).toBe(true);
  const controls = review.locator('.review-actions > button');
  await expect(controls).toHaveCount(7);
  if (testInfo.project.name === 'mobile') {
    for (const control of await controls.all()) {
      const box = await control.boundingBox();
      expect(box.width).toBeGreaterThanOrEqual(44);
      expect(box.height).toBeGreaterThanOrEqual(44);
    }
  }
  await page.screenshot({ path: testInfo.outputPath('review.png') });
  await review.getByRole('button', { name: 'More preview options' }).click();
  await expect(review.getByRole('region', { name: 'Preview options', exact: true })).toBeVisible();
  await review.getByRole('button', { name: 'Full preview size', exact: true }).click();
  await expect(review.getByRole('button', { name: 'Full preview size', exact: true })).toHaveAttribute('aria-pressed', 'true');
  await review.getByRole('button', { name: 'Fit prepared preview', exact: true }).click();
  await page.keyboard.press('Escape');
  await expect(review).toBeVisible();
  await expect(review.getByRole('region', { name: 'Preview options', exact: true })).toBeHidden();
  await expect(review.getByRole('button', { name: 'More preview options', exact: true })).toBeFocused();
  await review.getByRole('button', { name: 'Photo details', exact: true }).click();
  await page.screenshot({ path: testInfo.outputPath('review-details.png') });
  const favourite = review.getByRole('button', { name: /^[☆★] Favourite$/ });
  await expect(favourite).toBeEnabled();
  const initial = await favourite.getAttribute('aria-pressed');
  await favourite.click();
  await expect(favourite).toHaveAttribute('aria-pressed', initial === 'true' ? 'false' : 'true');
  await favourite.click();
  await expect(favourite).toHaveAttribute('aria-pressed', initial);
  await review.getByRole('button', { name: 'Move to trash', exact: true }).click();
  await expect(review.getByText('Open Trash to check its status', { exact: false })).toBeVisible();
  await review.getByRole('button', { name: 'Confirm move to trash', exact: true }).click();
  await expect(review.getByRole('region', { name: 'Photo status', exact: true }).getByRole('button', { name: 'Restore', exact: true })).toBeVisible();
  await review.getByRole('button', { name: 'Close photo details', exact: true }).click();
  await review.getByRole('button', { name: 'Close review workspace' }).click();
  await expect(open).toHaveCount(0);
  await page.getByRole('navigation').getByRole('button', { name: 'Trash', exact: true }).click();
  await page.getByRole('list', { name: 'Items in Trash' }).getByRole('button', { name: new RegExp(fixture.replaceAll('.', '\\.')) }).click();
  const status = page.getByRole('complementary', { name: 'Selected Trash item status' });
  await status.getByRole('button', { name: 'Restore', exact: true }).click();
  await status.getByRole('button', { name: 'Confirm restore', exact: true }).click();
  await expect(page.getByText('Trash is empty.', { exact: true })).toBeVisible();
  await page.getByRole('navigation').getByRole('button', { name: 'Timeline', exact: true }).click();
  await revealPhoto(page, fixture);
  await page.reload();
  await revealPhoto(page, fixture);
  await page.getByRole('button', { name: 'Open account menu' }).click();
  expect(errors).toEqual([]);
  await page.getByRole('button', { name: 'Sign out', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Sign in', exact: true })).toBeVisible();
  // Requests already in flight when the session is revoked must fail closed.
  // Only that precise post-sign-out media response is an expected diagnostic.
  expect(errors.filter(error => typeof error !== 'object' ||
    error.message !== 'Failed to load resource: the server responded with a status of 401 (Unauthorized)' ||
    !/^\/api\/v1\/previews\/[0-9a-f-]+$/.test(error.path))).toEqual([]);
  console.log(JSON.stringify({ viewport: testInfo.project.name, dailyJourneyMs: Date.now() - started, expectedRevokedMediaResponses: errors.length }));
});

test('upload workspace delivers a ready catalogue item', async ({ page }, testInfo) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  page.on('console', message => { if (message.type() === 'error') errors.push({ message: message.text(), path: message.location().url ? new URL(message.location().url).pathname : '' }); });
  await signIn(page);
  await page.getByRole('button', { name: 'Upload photos', exact: true }).click();
  const upload = page.getByRole('dialog', { name: 'Upload photographs', exact: true });
  const filename = `dev-browser-${testInfo.project.name}-${Date.now()}.png`;
  await upload.getByLabel('Choose photographs to upload').setInputFiles({ name: filename, mimeType: 'image/png', buffer: readFileSync(fixtureFile) });
  await expect(upload.getByRole('listitem').filter({ hasText: filename })).toContainText('Ready', { timeout: 90_000 });
  await upload.getByRole('button', { name: 'Close', exact: true }).click();
  const open = page.getByRole('button', { name: `Open ${filename}`, exact: true });
  await expect(open).toBeVisible();
  await open.scrollIntoViewIfNeeded();
  // Visible missing previews must arrive without another user action.
  await expect.poll(() => open.locator('img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  expect(errors).toEqual([]);
});

test('Review loads details on demand and completes an edit after hiding them', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  page.on('console', message => { if (message.type() === 'error') errors.push(message.text()); });
  await signIn(page);
  await expect(page.locator('.timeline-virtual-card').first()).toBeVisible();
  const metadataReads = [];
  page.on('request', request => {
    const path = new URL(request.url()).pathname;
    if (request.method() === 'GET' && /^\/api\/v1\/gallery\/assets\/[^/]+\/(preferences|library-preferences|source-mutation|albums|user-tags|capture-date-correction|location)$/.test(path)) metadataReads.push(path);
  });
  await (await revealPhoto(page, fixture)).click();
  const review = page.getByRole('dialog', { name: fixture, exact: true });
  await expect(review).toBeVisible();
  await expect.poll(() => review.locator('.review-image img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  expect(metadataReads).toEqual([]);
  await review.getByRole('button', { name: 'Photo details', exact: true }).click();
  const favourite = review.getByRole('button', { name: /^[☆★] Favourite$/ });
  await expect(favourite).toBeEnabled();
  const initial = await favourite.getAttribute('aria-pressed');
  expect(metadataReads.filter(path => path.endsWith('/preferences'))).toHaveLength(1);
  let reportCommitted;
  const committed = new Promise(resolve => { reportCommitted = resolve; });
  let releaseResponse;
  const responseGate = new Promise(resolve => { releaseResponse = resolve; });
  await page.route('**/preferences/commands', async route => {
    const response = await route.fetch();
    reportCommitted();
    await responseGate;
    await route.fulfill({ response });
  });
  try {
    await favourite.click();
    await committed;
    await review.getByRole('button', { name: 'Close photo details', exact: true }).click();
    releaseResponse();
    await expect(review.getByRole('button', { name: /^[☆★] Favourite$/, includeHidden: true })).toHaveAttribute('aria-pressed', initial === 'true' ? 'false' : 'true');
  } finally {
    releaseResponse();
    await page.unroute('**/preferences/commands');
  }
  await review.getByRole('button', { name: 'Photo details', exact: true }).click();
  await expect(favourite).toBeEnabled();
  expect(metadataReads.filter(path => path.endsWith('/preferences'))).toHaveLength(1);
  await favourite.click();
  await expect(favourite).toHaveAttribute('aria-pressed', initial);
  await review.getByRole('button', { name: 'Close photo details', exact: true }).click();
  const readCount = metadataReads.length;
  const navigation = review.getByRole('button', { name: 'Next photo', exact: true });
  const previous = review.getByRole('button', { name: 'Previous photo', exact: true });
  await (await navigation.isEnabled() ? navigation : previous).click();
  const nextReview = page.getByRole('dialog');
  await expect(nextReview).not.toHaveAccessibleName(fixture);
  await expect.poll(() => nextReview.locator('.review-image img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  expect(metadataReads).toHaveLength(readCount);
  await nextReview.getByRole('button', { name: 'Photo details', exact: true }).click();
  await expect(nextReview.getByRole('button', { name: /^[☆★] Favourite$/ })).toBeEnabled();
  expect(metadataReads.filter(path => path.endsWith('/preferences'))).toHaveLength(2);
  expect(new Set(metadataReads.map(path => path.split('/')[5])).size).toBe(2);
  expect(errors).toEqual([]);
});

test('Folders fixture controls and live album menus stay out of the photo area', async ({ page }, testInfo) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  page.on('console', message => { if (message.type() === 'error') errors.push({ message: message.text(), path: message.location().url ? new URL(message.location().url).pathname : '' }); });
  await signIn(page);
  const nav = page.getByRole('navigation');
  // Managed uploads have no Folders source. Only this folder listing is a UI
  // fixture; photo delivery and the Albums workflow continue using the real API.
  await expect(page.locator('.timeline-virtual-card').first()).toBeVisible();
  const galleryResponse = await page.request.get('/api/v1/photos?limit=1&selection={"name":"dev-pattern"}');
  expect(galleryResponse.ok()).toBe(true);
  const listed = (await galleryResponse.json()).photos[0];
  const photo = {
    asset_id: listed.id, revision_id: listed.version, library_id: listed.library, library_name: 'My photos', filename: listed.name,
    width: listed.width, height: listed.height, created_at: listed.added, date_basis: 'import', previews: listed.previews,
  };
  const fixtureSource = { source_id: '00000000-0000-4000-8000-000000000001', kind: 'local_readonly', label: 'Local source 1', library_id: photo.library_id, library_name: photo.library_name, photo_count: 1 };
  await page.route('**/api/v1/gallery/folders?*', async route => {
    const selectedSource = new URL(route.request().url()).searchParams.has('source_id');
    await route.fulfill({ json: selectedSource
      ? { sources: [], source: fixtureSource, path: '/', breadcrumbs: [], entries: [{ kind: 'photo', name: photo.filename, path: `/${photo.filename}`, item: photo }] }
      : { sources: [fixtureSource], path: '/', breadcrumbs: [], entries: [] } });
  });
  await nav.getByRole('button', { name: 'Folders', exact: true }).click();
  const refine = page.getByRole('button', { name: 'Refine folders', exact: true });
  await expect(refine).toHaveAttribute('aria-expanded', 'false');
  await refine.click();
  await expect(page.locator('#folder-refinement')).toBeVisible();
  await refine.click();
  await expect(page.locator('#folder-refinement')).toHaveCount(0);
  const source = page.getByRole('list', { name: 'Authorized sources' }).getByRole('button').first();
  await source.click();
  await expect(page.getByRole('navigation', { name: 'Folder breadcrumbs' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Open this folder in Timeline', exact: true })).toBeHidden();
  await page.getByRole('button', { name: 'Folder options', exact: true }).click();
  await expect(page.getByRole('region', { name: 'Folder options', exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('button', { name: 'Folder options', exact: true })).toBeFocused();
  await expect.poll(() => page.locator('.folder-photo-section img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  await page.screenshot({ path: testInfo.outputPath('folders.png') });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
  await nav.getByRole('button', { name: 'Albums', exact: true }).click();
  await expect(page.locator('.smart-albums-section')).toHaveCount(0);
  const kinds = page.getByRole('group', { name: 'Album type' });
  await kinds.getByRole('button', { name: 'Smart albums', exact: true }).click();
  await expect(page.locator('.smart-albums-section')).toBeVisible();
  await expect(page.locator('.albums-layout')).toHaveCount(0);
  await kinds.getByRole('button', { name: 'Albums', exact: true }).click();
  const albumName = `Browser album ${testInfo.project.name} ${Date.now()}`;
  await page.getByRole('button', { name: 'New album', exact: true }).click();
  await page.getByLabel('New album name', { exact: true }).fill(albumName);
  await page.getByRole('button', { name: 'Create', exact: true }).click();
  await expect(page.getByRole('heading', { name: albumName, exact: true })).toBeVisible();
  await expect(page.getByLabel('Rename album', { exact: true })).toBeHidden();
  await page.getByRole('button', { name: 'Album actions', exact: true }).click();
  await page.getByLabel('Rename album', { exact: true }).fill(`${albumName} renamed`);
  await page.getByRole('button', { name: 'Rename', exact: true }).click();
  await expect(page.getByRole('heading', { name: `${albumName} renamed`, exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await page.getByRole('button', { name: 'Album display options', exact: true }).click();
  await expect(page.getByRole('region', { name: 'Album display options', exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await nav.getByRole('button', { name: 'Timeline', exact: true }).click();
  for (const filename of [fixture, 'dev-pattern-02.png']) {
    await (await revealPhoto(page, filename)).click();
    const review = page.getByRole('dialog', { name: filename, exact: true });
    await review.getByRole('button', { name: 'Photo details', exact: true }).click();
    const membership = review.locator('.review-album-row').filter({ hasText: `${albumName} renamed` });
    await membership.getByRole('button', { name: 'Add', exact: true }).click();
    await expect(membership.getByRole('button', { name: 'Remove', exact: true })).toBeEnabled();
    await review.getByRole('button', { name: 'Close photo details', exact: true }).click();
    await review.getByRole('button', { name: 'Close review workspace', exact: true }).click();
  }
  await nav.getByRole('button', { name: 'Albums', exact: true }).click();
  await page.locator('.album-list-items').getByRole('button', { name: `${albumName} renamed`, exact: true }).click();
  const albumCards = page.locator('.album-photo-grid .photo-card');
  await expect(albumCards).toHaveCount(2);
  await expect(page.locator('.album-reorder-controls')).toHaveCount(0);
  await page.getByRole('button', { name: 'Reorder', exact: true }).click();
  await expect(page.locator('.album-reorder-controls')).toHaveCount(2);
  const firstName = await albumCards.first().getByRole('button', { name: /^Open / }).getAttribute('aria-label');
  await albumCards.first().getByRole('button', { name: 'Move to end', exact: true }).click();
  await expect(albumCards.first().getByRole('button', { name: /^Open / })).not.toHaveAttribute('aria-label', firstName);
  await page.getByRole('button', { name: 'Done reordering', exact: true }).click();
  await expect(page.locator('.album-reorder-controls')).toHaveCount(0);
  await albumCards.first().scrollIntoViewIfNeeded();
  await expect.poll(() => albumCards.locator('img').evaluateAll(images => images.length > 0 && images.every(image => image.complete && image.naturalWidth > 0))).toBe(true);
  await page.screenshot({ path: testInfo.outputPath('albums.png') });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
  expect(errors).toEqual([]);
});

test('visible pending previews arrive without replacing loaded pages', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  // The photos and their pictures are real. Only the page says that there are none yet.
  await page.route('**/api/v1/photos?*', async route => {
    const url = new URL(route.request().url());
    onlyNamed(url, 'dev-pattern');
    url.searchParams.set('limit', '2');
    const response = await route.fetch({ url: url.href });
    const body = await response.json();
    await route.fulfill({ response, json: { ...body, photos: body.photos.map(photo => ({ ...photo, previews: {} })) } });
  });
  let requests = 0;
  page.on('request', request => { if (new URL(request.url()).pathname === '/api/v1/previews/requests') requests += 1; });
  await signIn(page);
  const cards = page.locator('.timeline-virtual-card');
  await expect(cards).toHaveCount(2);
  const more = page.getByRole('button', { name: 'Load more photographs', exact: true });
  await more.click();
  await expect(cards).toHaveCount(4);
  await expect.poll(() => cards.locator('img').evaluateAll(images => images.length === 4 && images.every(image => image.complete && image.naturalWidth > 0))).toBe(true);
  await expect(more).toBeVisible();
  // One request asks for all visible photos of a page.
  expect(requests).toBeLessThanOrEqual(3);
  expect(errors).toEqual([]);
});

test('a card loads the picture that fits its size', async ({ page }, testInfo) => {
  await page.route('**/api/v1/photos?*', async route => {
    const url = new URL(route.request().url());
    onlyNamed(url, 'dev-pattern');
    await route.continue({ url: url.href });
  });
  const timeline = page.waitForResponse(response => new URL(response.url()).pathname === '/api/v1/photos');
  await signIn(page);
  const { photos } = await (await timeline).json();
  const { previews } = photos.find(photo => photo.name === fixture);
  expect(previews.small.id).not.toBe(previews.medium.id);
  const image = (await revealPhoto(page, fixture)).locator('img');
  await expect.poll(() => image.evaluate(element => element.complete && element.naturalWidth > 0)).toBe(true);
  // The browser knows the width of the card only if the picture is lazy before it gets its addresses.
  const { address, needed } = await image.evaluate(element => ({
    address: new URL(element.currentSrc).pathname,
    needed: element.getBoundingClientRect().width * devicePixelRatio,
  }));
  expect(needed).toBeLessThanOrEqual(previews.small.width);
  expect(address, `${testInfo.project.name}: ${needed} pixels needed`).toBe(`/api/v1/previews/${previews.small.id}`);
});

test('Review locks page scrolling, supports filmstrip drag, and zooms into original pixels', async ({ page }, testInfo) => {
  if (testInfo.project.name === 'desktop') await page.setViewportSize({ width: 760, height: 800 });
  await page.route('**/api/v1/photos?*', async route => {
    const url = new URL(route.request().url());
    onlyNamed(url, 'dev-pattern');
    await route.continue({ url: url.href });
  });
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  let pyramidRequests = 0;
  let deliveredTiles = 0;
  page.on('response', response => {
    if (new URL(response.url()).pathname.match(/\/deep-zoom\/.+\/0\/default\.jpg$/) && response.status() === 200) deliveredTiles += 1;
  });
  page.on('request', request => {
    if (request.method() === 'POST' && new URL(request.url()).pathname.endsWith('/deep-zoom/prepare')) pyramidRequests += 1;
  });
  await signIn(page);
  await (await revealPhoto(page, fixture)).click();
  const review = page.getByRole('dialog', { name: fixture, exact: true });
  await expect(review).toBeVisible();
  await expect.poll(() => review.locator('.review-image img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  expect(await page.evaluate(() => getComputedStyle(document.documentElement).overflowY)).toBe('hidden');
  const originalScroll = await page.evaluate(() => scrollY);
  await page.mouse.wheel(0, 300);
  expect(await page.evaluate(() => scrollY)).toBe(originalScroll);
  const strip = review.locator('nav.review-filmstrip');
  await expect(review.locator('header').getByRole('group', { name: 'Zoom controls' })).toHaveCount(0);
  await expect(review.locator('.review-filmstrip-toolbar')).toHaveCount(0);
  if (testInfo.project.name === 'desktop') {
    await expect.poll(() => strip.evaluate(element => element.scrollWidth > element.clientWidth)).toBe(true);
    const box = await strip.boundingBox();
    // The selected fixture is at the end of the strip. Drag right to reveal
    // earlier photographs from its naturally revealed position.
    await expect.poll(() => strip.evaluate(element => element.scrollLeft)).toBeGreaterThan(40);
    const start = await strip.evaluate(element => element.scrollLeft);
    await page.mouse.move(box.x + box.width * .25, box.y + box.height / 2);
    await page.mouse.down();
    await page.mouse.move(box.x + box.width * .7, box.y + box.height / 2, { steps: 12 });
    await page.mouse.up();
    await expect.poll(() => strip.evaluate(element => element.scrollLeft)).toBeLessThan(start - 20);
    await expect(review).toHaveAccessibleName(fixture);
    await strip.locator('button:not([aria-current="true"])').last().click();
    await expect(page.getByRole('dialog')).not.toHaveAccessibleName(fixture);
    await page.getByRole('button', { name: 'Close review workspace', exact: true }).click();
    await (await revealPhoto(page, fixture)).click();
  }
  await expect.poll(() => review.locator('.review-image img').evaluateAll(images => images.some(image => image.complete && image.naturalWidth > 0))).toBe(true);
  const zoom = review.getByRole('group', { name: 'Zoom controls', exact: true });
  if (testInfo.project.name === 'desktop') {
    const stageBox = await review.locator('.review-image').boundingBox();
    await page.mouse.click(stageBox.x + stageBox.width / 2, stageBox.y + stageBox.height / 2);
  }
  else await zoom.getByRole('button', { name: 'Zoom in', exact: true }).click();
  await expect(review.locator('.review-image')).toHaveClass(/review-image-full-preview/);
  expect(pyramidRequests).toBe(0);
  const stage = review.locator('.review-image');
  const stageBox = await stage.boundingBox();
  const imageWidth = () => stage.locator('img').evaluate(image => image.getBoundingClientRect().width);
  if (testInfo.project.name === 'desktop') {
    const pointer = { x: stageBox.x + stageBox.width * .55, y: stageBox.y + stageBox.height * .55 };
    const pointInPhoto = () => stage.locator('img').evaluate((image, point) => {
      const box = image.getBoundingClientRect();
      return { x: (point.x - box.left) / box.width, y: (point.y - box.top) / box.height };
    }, pointer);
    const beforePoint = await pointInPhoto();
    const beforeWidth = await imageWidth();
    await page.mouse.move(pointer.x, pointer.y);
    await page.mouse.wheel(0, -140);
    await expect.poll(imageWidth).toBeGreaterThan(beforeWidth * 1.1);
    const afterPoint = await pointInPhoto();
    expect(Math.abs(afterPoint.x - beforePoint.x)).toBeLessThan(.015);
    expect(Math.abs(afterPoint.y - beforePoint.y)).toBeLessThan(.015);
    const beforePan = await stage.evaluate(element => element.scrollLeft);
    await page.mouse.down();
    await page.mouse.move(pointer.x - 70, pointer.y - 40, { steps: 10 });
    await page.mouse.up();
    await expect.poll(() => stage.evaluate(element => element.scrollLeft)).toBeGreaterThan(beforePan + 20);
    await expect(stage).toHaveClass(/review-image-full-preview/);
    await expect(review).toHaveAccessibleName(fixture);
  } else {
    await zoom.getByRole('button', { name: 'Fit photograph', exact: true }).click();
    const cdp = await page.context().newCDPSession(page);
    const center = { x: stageBox.x + stageBox.width / 2, y: stageBox.y + stageBox.height / 2 };
    const touchPoints = spread => [{ x: center.x - spread, y: center.y, id: 1 }, { x: center.x + spread, y: center.y, id: 2 }];
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: touchPoints(40) });
    for (const spread of [50, 60, 70, 80]) await cdp.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: touchPoints(spread) });
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
    await expect(stage).toHaveClass(/review-image-full-preview/);
    await expect.poll(imageWidth).toBeGreaterThan(stageBox.width * 1.5);
    expect(await page.evaluate(() => visualViewport.scale)).toBe(1);
    await cdp.detach();
  }
  await page.screenshot({ path: testInfo.outputPath('prepared-photo-controls.png') });
  await zoom.getByRole('button', { name: 'Zoom to original pixels', exact: true }).click();
  const pixels = review.getByRole('application', { name: 'Original-pixel viewer', exact: true });
  await expect(pixels).toBeVisible({ timeout: 90_000 });
  await expect(pixels.getByRole('button', { name: 'Actual pixels', exact: true })).toBeEnabled();
  await pixels.getByRole('button', { name: 'Zoom in', exact: true }).click();
  await pixels.getByRole('button', { name: 'Zoom out', exact: true }).click();
  await pixels.getByRole('button', { name: 'Actual pixels', exact: true }).click();
  await expect.poll(() => deliveredTiles).toBeGreaterThan(0);
  expect(pyramidRequests).toBeGreaterThan(0);
  expect(await review.evaluate(element => element.scrollWidth <= element.clientWidth + 1)).toBe(true);
  await page.screenshot({ path: testInfo.outputPath('original-pixels-controls.png') });
  await pixels.getByRole('button', { name: 'Exit zoom', exact: true }).click();
  await expect(review.locator('.ordinary-preview-content')).toBeVisible();
  if (testInfo.project.name === 'desktop') await page.setViewportSize({ width: 1440, height: 900 });
  await review.getByRole('button', { name: 'More preview options', exact: true }).click();
  const positions = review.getByRole('group', { name: 'Filmstrip position', exact: true });
  if (testInfo.project.name === 'desktop') {
    await positions.getByRole('button', { name: 'Side', exact: true }).click();
    await expect(review.locator('.review-filmstrip-shell')).toHaveClass(/review-filmstrip-side/);
    await page.keyboard.press('Escape');
    const photoBox = await review.locator('.review-stage-shell').boundingBox();
    const stripBox = await strip.boundingBox();
    expect(stripBox.x).toBeGreaterThanOrEqual(photoBox.x + photoBox.width);
    expect(Math.abs(stripBox.y - photoBox.y)).toBeLessThan(2);
    await page.screenshot({ path: testInfo.outputPath('review-side-filmstrip.png') });
    await review.getByRole('button', { name: 'More preview options', exact: true }).click();
    await positions.getByRole('button', { name: 'Bottom', exact: true }).click();
  } else await expect(positions.getByRole('button', { name: 'Side', exact: true })).toBeDisabled();
  await page.keyboard.press('Escape');
  await page.getByRole('button', { name: 'Close review workspace', exact: true }).click();
  expect(await page.evaluate(() => getComputedStyle(document.documentElement).overflowY)).not.toBe('hidden');
  expect(errors).toEqual([]);
});

test('an administrator chooses a map and Places shows it', async ({ page }, testInfo) => {
  const blocked = [];
  page.on('console', message => { if (/Content Security Policy/i.test(message.text())) blocked.push(message.text()); });
  const tiles = [];
  await page.route('https://tiles.openfreemap.org/**', route => {
    const { pathname } = new URL(route.request().url());
    const headers = { 'Access-Control-Allow-Origin': '*' };
    if (pathname === '/styles/liberty') {
      return route.fulfill({ headers, json: {
        version: 8,
        glyphs: 'https://tiles.openfreemap.org/fonts/{fontstack}/{range}.pbf',
        sources: { land: { type: 'vector', tiles: ['https://tiles.openfreemap.org/land/{z}/{x}/{y}.pbf'], maxzoom: 14 } },
        layers: [
          { id: 'sea', type: 'background', paint: { 'background-color': '#9cc3d5' } },
          { id: 'land', type: 'fill', source: 'land', 'source-layer': 'land', paint: { 'fill-color': '#e9e4d4' } },
        ],
      } });
    }
    // A tile without layers is valid. A worker requests it, which has its own content policy.
    if (pathname.startsWith('/land/')) tiles.push(pathname);
    return route.fulfill({ headers, contentType: 'application/x-protobuf', body: Buffer.alloc(0) });
  });
  const choose = async name => {
    await page.getByRole('button', { name: 'Open account menu', exact: true }).click();
    await page.getByRole('link', { name: 'Settings', exact: true }).click();
    await page.getByRole('navigation', { name: 'Settings', exact: true }).getByRole('link', { name: 'Map', exact: true }).click();
    await page.getByRole('radio', { name }).check();
    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Saved.' })).toBeVisible();
  };

  await signIn(page);
  await expect(page.locator('.timeline-virtual-card').first()).toBeVisible();
  await choose(/OpenFreeMap/);
  await page.screenshot({ path: testInfo.outputPath('map-setting.png') });
  await page.getByRole('link', { name: 'Open the map', exact: true }).click();
  await expect(page.locator('.maplibregl-canvas')).toBeVisible();
  await expect(page.locator('.map-state')).toBeHidden();
  await expect.poll(() => tiles.length).toBeGreaterThan(0);
  await page.screenshot({ path: testInfo.outputPath('places.png') });
  expect(blocked).toEqual([]);

  await choose(/No map/);
  await page.goto('/?view=places');
  await expect(page.getByRole('button', { name: 'Choose a map', exact: true })).toBeVisible();

  // This page was loaded without a map server, so the browser would refuse the new one.
  await choose(/OpenFreeMap/);
  await page.getByRole('navigation', { name: 'Main', exact: true }).getByRole('link', { name: 'Places', exact: true }).click();
  await expect(page.locator('.maplibregl-canvas')).toBeVisible();
  await expect(page.locator('.map-state')).toBeHidden();
  expect(blocked).toEqual([]);
  await choose(/No map/);
});

test('every page of the settings opens, and the way back leads to the photos', async ({ page }, testInfo) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  page.on('console', message => { if (message.type() === 'error') errors.push(message.text()); });
  await signIn(page);
  await page.getByRole('button', { name: 'Open account menu' }).click();
  await page.getByRole('link', { name: 'Settings', exact: true }).click();
  const list = page.getByRole('navigation', { name: 'Settings', exact: true });
  await expect(list).toBeVisible();
  const addresses = await list.getByRole('link').evaluateAll(links => links.map(link => new URL(link.href).pathname));
  expect(addresses).toContain('/settings/account');
  expect(addresses).toContain('/settings/people');
  for (const address of addresses) {
    await page.goto(address);
    await expect(page.getByRole('main').getByText('Loading…')).toHaveCount(0);
    await expect(page.getByRole('main').getByRole('alert')).toHaveCount(0);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1), address).toBe(true);
    await page.screenshot({ path: testInfo.outputPath(`${address.split('/').at(-1)}.png`), fullPage: true });
  }
  await page.getByRole('navigation', { name: 'Main', exact: true }).getByRole('link', { name: 'Photos', exact: true }).click();
  await expect(page.locator('.timeline-virtual-card').first()).toBeVisible();
  expect(errors).toEqual([]);
});
