import { expect, test as plain } from '@playwright/test';
import { mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { networkInterfaces } from 'node:os';

const passwordFile = new URL('../../var/dev/secrets/admin.password', import.meta.url);

/** The photos of "make dev-seed", also when the library has others. */
const patterns = '/?words=dev-pattern';

/** Every journey starts signed in, and fails when the browser reports an error. */
const test = plain.extend({
  page: async ({ page }, use) => {
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    page.on('console', (message) => {
      // The gallery first asks what is in a folder that is to go to the trash, and the answer to that is an error.
      if (message.type() === 'error' && !/ 409 .*\/trash$/.test(`${message.text()} ${message.location().url}`)) errors.push(`${message.text()} ${message.location().url}`);
    });
    await page.goto(patterns);
    await page.getByLabel('Username', { exact: true }).fill('dev.admin');
    // Playwright prints what it could not fill in.
    try {
      await page.getByLabel('Password', { exact: true }).fill(readFileSync(passwordFile, 'utf8').trim());
    } catch {
      throw new Error('The password could not be filled in.');
    }
    await page.getByRole('button', { name: 'Sign in', exact: true }).click();
    await expect(tiles(page).first()).toBeVisible();
    await use(page);
    expect(errors).toEqual([]);
  }
});

const tiles = (page) => page.locator('.tile a');
const tile = (page, id) => page.locator(`.tile a[data-photo="${id}"]`);
const idOf = (link) => link.getAttribute('data-photo');
const button = (page, name) => page.getByRole('button', { name, exact: true }).filter({ visible: true });
const says = (page, text) => expect(page.getByRole('status').filter({ hasText: text })).toBeVisible();
/** Takes pictures, or the places for them. A place without its picture is still waiting for it. */
const shown = (places) => places.length > 0 && places.every((place) => {
  const images = place.matches('img') ? [place] : [...place.querySelectorAll('img')];
  return images.length > 0 && images.every((image) => image.complete && image.naturalWidth > 0);
});
const picturesOf = (place) => expect.poll(() => place.evaluateAll(shown)).toBe(true);
const fits = async (page) => expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1), page.url()).toBe(true);

async function choose(page, ...ids) {
  for (const id of ids) {
    await tile(page, id).focus();
    await page.keyboard.press('x');
  }
}

test('look at a photo, mark it, move it to the trash and take it out again', async ({ page }, testInfo) => {
  await picturesOf(tiles(page).first().locator('img'));
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('photos.png') });

  const id = await idOf(tiles(page).first());
  await tile(page, id).click();
  const viewer = page.getByRole('dialog', { name: 'Photo', exact: true });
  await picturesOf(viewer.locator('.strip img'));
  await page.screenshot({ path: testInfo.outputPath('photo.png') });
  const favourite = viewer.getByRole('button', { name: 'Favourite', exact: true });
  // An interrupted run may have left the mark.
  if ((await favourite.getAttribute('aria-pressed')) === 'true') await favourite.click();
  await expect(favourite).toHaveAttribute('aria-pressed', 'false');
  await favourite.click();
  await expect(favourite).toHaveAttribute('aria-pressed', 'true');
  await viewer.getByRole('button', { name: 'Details', exact: true }).click();
  await expect(viewer.getByText('dev-pattern-', { exact: false }).first()).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('details.png') });
  await viewer.getByRole('button', { name: 'Move to the trash', exact: true }).click();
  await says(page, '1 photo moved to the trash');
  await button(page, 'Back to the photos').click();
  await expect(tile(page, id)).toHaveCount(0);

  await page.goto('/trash');
  await tile(page, id).click();
  await button(page, 'Restore').click();
  await says(page, '1 photo restored');
  await page.goto('/favourites?words=dev-pattern');
  await expect(tile(page, id)).toBeVisible();
  await tile(page, id).click();
  await expect(favourite).toHaveAttribute('aria-pressed', 'true');
  await favourite.click();
  await expect(favourite).toHaveAttribute('aria-pressed', 'false');
});

test('change several photos at once, and take it back', async ({ page }) => {
  const [one, other] = await tiles(page).evaluateAll((links) => links.slice(0, 2).map((link) => link.dataset.photo));
  await choose(page, one, other);
  await expect(page.getByRole('toolbar').getByText('2 photos chosen')).toBeVisible();
  await button(page, 'Change the date').click();
  await page.getByLabel('Day', { exact: true }).fill('2024-07-19');
  await button(page, 'Save').click();
  await says(page, 'Date of 2 photos changed');
  await expect(page.getByRole('heading', { name: '19 July 2024' })).toBeVisible();
  await button(page, 'Undo').click();
  await expect(page.getByRole('heading', { name: '19 July 2024' })).toHaveCount(0);
});

test('make an album and take a photo out of it', async ({ page }, testInfo) => {
  const [one, other] = await tiles(page).evaluateAll((links) => links.slice(0, 2).map((link) => link.dataset.photo));
  const name = `Test ${testInfo.project.name}`;
  await choose(page, one, other);
  await button(page, 'Add to an album').click();
  await page.getByRole('dialog').getByRole('textbox').first().fill(name);
  await button(page, `Create “${name}”`).click();
  await says(page, `2 photos added to ${name}`);

  await page.goto('/albums');
  await page.getByRole('link', { name: new RegExp(name) }).click();
  await expect(page.getByRole('heading', { name, exact: true })).toBeVisible();
  await expect(tiles(page)).toHaveCount(2);
  await page.screenshot({ path: testInfo.outputPath('album.png') });
  await choose(page, one);
  await button(page, 'Remove from this album').click();
  await expect(tiles(page)).toHaveCount(1);
  await button(page, 'Undo').click();
  await expect(tiles(page)).toHaveCount(2);

  await button(page, 'Edit the album').click();
  await button(page, 'Delete the album').click();
  await button(page, 'Delete it now').click();
  await expect(page).toHaveURL(/\/albums$/);
  await expect(page.getByRole('link', { name: new RegExp(name) })).toHaveCount(0);
});

test('give photos a tag, find them by it, and keep the search as an album', async ({ page }, testInfo) => {
  const [one, other] = await tiles(page).evaluateAll((links) => links.slice(0, 2).map((link) => link.dataset.photo));
  const tag = `Tested on ${testInfo.project.name}`;
  await choose(page, one, other);
  await button(page, 'Add or remove tags').click();
  const dialog = page.getByRole('dialog', { name: 'Tags of 2 photos' });
  await dialog.getByLabel('Add a tag', { exact: true }).fill(tag);
  await dialog.getByRole('button', { name: `New tag “${tag}”`, exact: true }).click();
  await button(page, 'Save').click();
  await says(page, 'Tags of 2 photos changed');

  await page.goto('/');
  await expect(tiles(page).first()).toBeVisible();
  const search = page.getByRole('combobox', { name: 'Search' });
  await search.focus();
  await search.fill('TESTED ON');
  await expect(page.getByRole('option', { name: `${tag} 2 photos` })).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('suggestions.png') });
  await page.getByRole('option', { name: `${tag} 2 photos` }).click();
  await expect(tiles(page)).toHaveCount(2);
  await expect(page.getByRole('link', { name: `Remove ${tag}` })).toBeVisible();
  // Whoever gets this address sees the same name, although nobody has picked it there.
  await page.reload();
  await expect(page.getByRole('link', { name: `Remove ${tag}` })).toBeVisible();

  await button(page, 'Keep as an album').click();
  await page.getByRole('dialog').getByLabel('Name', { exact: true }).fill(tag);
  await button(page, `Create “${tag}”`).click();
  await expect(page.getByRole('heading', { name: tag, exact: true })).toBeVisible();
  await expect(tiles(page)).toHaveCount(2);
  const album = page.url();

  await choose(page, one, other);
  await button(page, 'Add or remove tags').click();
  await page.getByRole('dialog').getByRole('button', { name: `Remove ${tag}`, exact: true }).click();
  await button(page, 'Save').click();
  await says(page, 'Tags of 2 photos changed');
  // They do not belong to this page any more, so nothing else can be done with them here.
  await expect(tiles(page)).toHaveCount(0);
  await expect(page.getByRole('toolbar')).toHaveCount(0);
  await page.goto(album);
  await expect(page.getByText('No photo fits this album')).toBeVisible();
  await button(page, 'Edit the album').click();
  await button(page, 'Delete the album').click();
  await button(page, 'Delete it now').click();
  await expect(page).toHaveURL(/\/albums$/);
});

test('download the originals of several photos', async ({ page }) => {
  const [one, other] = await tiles(page).evaluateAll((links) => links.slice(0, 2).map((link) => link.dataset.photo));
  await choose(page, one, other);
  const saved = page.waitForEvent('download');
  await button(page, 'Download the originals').click();
  const download = await saved;
  expect(download.suggestedFilename()).toMatch(/^photos-\d{4}-\d\d-\d\d\.zip$/);
  const archive = readFileSync(await download.path());
  const names = [...archive.toString('latin1').matchAll(/PK\x01\x02.{42}(dev-pattern-[\w.-]+?\.(?:jpg|png|webp|tiff?))/gs)].map(([, name]) => name);
  expect(new Set(names).size).toBe(2);
  // Often there is more to do with the same photos.
  await expect(page.getByRole('toolbar').getByText('2 photos chosen')).toBeVisible();
});

test('go from one photo to the next', async ({ page }) => {
  await tiles(page).first().click();
  await picturesOf(page.locator('dialog .strip img'));
  const first = page.url();
  await page.keyboard.press('ArrowRight');
  await expect.poll(() => page.url()).not.toBe(first);
  await page.keyboard.press('ArrowLeft');
  await expect.poll(() => page.url()).toBe(first);
  await page.keyboard.press('Escape');
  await expect(page).toHaveURL(new RegExp(`${patterns.replace('?', '\\?')}$`));
});

// The browser shows a JPEG itself. For a PNG, the server makes a picture with all pixels.
for (const format of ['png', 'jpeg']) test(`upload a large ${format} and zoom into every detail`, async ({ page, isMobile }, testInfo) => {
  const filename = `dev-browser-${testInfo.project.name}-${Date.now()}.${format}`;
  const painted = await page.evaluate(async (format) => {
    const canvas = Object.assign(document.createElement('canvas'), { width: 5200, height: 3600 });
    const paint = canvas.getContext('2d');
    for (let x = 0; x < 52; x += 1) for (let y = 0; y < 36; y += 1) {
      paint.fillStyle = `hsl(${x * 7} 60% ${30 + y}%)`;
      paint.fillRect(x * 100, y * 100, 100, 100);
    }
    return canvas.toDataURL(`image/${format}`).split(',')[1];
  }, format);
  await page.goto('/');
  await button(page, 'Upload').click();
  await page.getByRole('dialog').locator('input[type=file]').setInputFiles({ name: filename, mimeType: `image/${format}`, buffer: Buffer.from(painted, 'base64') });
  await expect(page.getByRole('status').filter({ hasText: /^1 photo uploaded$/ })).toBeVisible({ timeout: 90_000 });

  await page.goto(`/?words=${filename}`);
  await expect(tiles(page)).toHaveCount(1);
  // The pictures are made while somebody looks at the page.
  await picturesOf(tiles(page).locator('img'));
  const originals = [];
  page.on('request', (request) => { if (request.url().includes('/original?')) originals.push(request); });
  await tiles(page).first().click();
  await picturesOf(page.locator('dialog .strip img'));
  const middle = { x: page.viewportSize().width / 2, y: page.viewportSize().height / 2 };
  if (isMobile) {
    const fingers = await page.context().newCDPSession(page);
    const touch = (type, spread) => fingers.send('Input.dispatchTouchEvent', {
      type, touchPoints: spread ? [{ x: middle.x - spread, y: middle.y, id: 1 }, { x: middle.x + spread, y: middle.y, id: 2 }] : []
    });
    await touch('touchStart', 20);
    for (let spread = 30; spread <= 180; spread += 15) await touch('touchMove', spread);
    await touch('touchEnd');
  } else {
    await button(page, 'Enlarge').click();
    await expect(button(page, 'Show the whole photo')).toBeVisible();
    await page.mouse.move(middle.x, middle.y);
    for (let turn = 0; turn < 6; turn += 1) await page.mouse.wheel(0, -300);
  }
  const widest = () => page.locator('dialog .stage img:not([srcset])').evaluateAll((pictures) => Math.max(...pictures.map((picture) => picture.naturalWidth)));
  await expect.poll(widest, { timeout: 90_000 }).toBe(5200);
  await expect(page.getByRole('status').filter({ hasText: 'Loading every detail' })).toHaveCount(0);
  expect(originals).toHaveLength(format === 'jpeg' ? 1 : 0);
  await page.screenshot({ path: testInfo.outputPath('zoomed.png') });
});

test('load pictures that fit, also those that are not made yet', async ({ page }) => {
  const photo = tiles(page).first().locator('img');
  await picturesOf(photo);
  // The picture itself only says how wide the page wants it, so the width of the file comes from the list of files.
  const { wide, needed } = await photo.evaluate((image) => {
    const file = image.srcset.split(', ').map((choice) => choice.split(' ')).find(([address]) => image.currentSrc.endsWith(address));
    return { wide: parseInt(file[1]), needed: Math.round(image.getBoundingClientRect().width) * devicePixelRatio };
  });
  expect(wide).toBeGreaterThanOrEqual(needed);

  // The photos and their pictures are real. Only the page hears that there are none yet.
  let requests = 0;
  page.on('request', (request) => { if (request.url().endsWith('/api/v1/previews/requests')) requests += 1; });
  await page.route('**/api/v1/photos?*', async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    await route.fulfill({ response, json: { ...body, photos: body.photos.map((each) => ({ ...each, previews: {} })) } });
  });
  await page.reload();
  await picturesOf(tiles(page));
  expect(requests).toBeLessThanOrEqual(4);
});

test('every page of the settings opens, and the way back leads to the photos', async ({ page }, testInfo) => {
  await page.goto('/settings');
  const list = page.getByRole('navigation', { name: 'Settings', exact: true });
  await expect(list).toBeVisible();
  const addresses = await list.getByRole('link').evaluateAll((links) => links.map((link) => new URL(link.href).pathname));
  expect(addresses).toContain('/settings/account');
  expect(addresses).toContain('/settings/accounts');
  for (const address of addresses) {
    // Nothing is wrong with a page as long as it waits for an answer.
    await page.goto(address, { waitUntil: 'networkidle' });
    await expect(page.getByRole('main')).toBeVisible();
    await expect(page.getByRole('main').getByText('Loading…')).toHaveCount(0);
    await expect(page.getByRole('main').getByRole('alert')).toHaveCount(0);
    await fits(page);
    await page.screenshot({ path: testInfo.outputPath(`${address.split('/').at(-1)}.png`), fullPage: true });
  }
  await page.getByRole('navigation', { name: 'Main', exact: true }).getByRole('link', { name: 'Photos', exact: true }).click();
  await expect(tiles(page).first()).toBeVisible();
});

test('compare the qualities of previews on a photo, and choose one', async ({ page }, testInfo) => {
  // The photos of the invented library have no files, so the gallery is asked for one that has.
  const pattern = await idOf(tiles(page).first());
  await page.route('**/previews/samples', (route) => route.continue({ postData: { ...route.request().postDataJSON(), asset_id: pattern } }));
  await page.goto('/settings/previews');
  const main = page.getByRole('main');
  await expect(main.getByRole('heading', { name: /^For your [\d,]+ photos$/ })).toBeVisible();
  const space = main.getByText(/^about .+ [KMGT]B/);
  await main.getByRole('radio', { name: /^JPEG XL/ }).check();
  await main.getByRole('radio', { name: /^Smaller files/ }).first().check();
  await expect(space).toHaveText(/ less than now$/);
  await main.getByText('Advanced', { exact: true }).click();
  await main.getByRole('slider', { name: 'Number for the quality', exact: true }).fill('72');
  await expect(main.getByRole('radio', { name: /^A number of your own/ })).toBeChecked();
  await expect(main.getByText(/^That is a score of about 73\./)).toBeVisible();

  // A click inside an explanation leaves it open, so that its text can be read to the end and copied.
  await main.getByRole('button', { name: /what the three qualities mean/ }).click();
  const explanation = main.getByRole('note', { name: /what the three qualities mean/i });
  await explanation.getByRole('table').click();
  await expect(explanation).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(explanation).toBeHidden();

  await button(page, 'Compare them on a photo').click();
  const both = page.getByRole('dialog', { name: 'One photo in two qualities', exact: true });
  const pictures = both.getByRole('group', { name: 'The photo in both qualities', exact: true }).getByRole('img');
  await expect(pictures).toHaveCount(2);
  await picturesOf(pictures);
  expect(await pictures.evaluateAll((images) => new Set(images.map((image) => `${image.naturalWidth}x${image.naturalHeight}`)).size)).toBe(1);
  await expect(both.getByRole('combobox', { name: 'Picture on the left', exact: true })).toHaveValue('original');
  const right = both.getByRole('combobox', { name: 'Picture on the right', exact: true });
  await expect(right).toHaveValue('jxl q72');
  // The other format follows by itself.
  await expect(right.locator('option[value="jpeg fine"]')).toBeEnabled();
  await right.selectOption('jpeg fine');
  await both.getByRole('button', { name: 'Side by side', exact: true }).click();
  await expect(both.getByRole('img', { name: 'Finest, JPEG', exact: true })).toBeVisible();
  await picturesOf(pictures);
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('compare.png') });
  await both.getByRole('button', { name: 'Use this one', exact: true }).click();
  await expect(both).toBeHidden();
  await expect(main.getByRole('radio', { name: /^Finest/ })).toBeChecked();
  await expect(main.getByRole('radio', { name: /^JPEG(?! XL)/ })).toBeChecked();

  await button(page, 'Save').click();
  await says(page, 'Saved. The gallery makes new previews in this way.');
  await expect(main.getByText('have previews from another choice.', { exact: false })).toBeVisible();
  await expect(button(page, 'Make these again')).toBeEnabled();

  await main.getByRole('radio', { name: /^JPEG(?! XL)/ }).check();
  await main.getByRole('radio', { name: /^Balanced/ }).first().check();
  await button(page, 'Save').click();
  await expect(button(page, 'Make all previews again')).toBeEnabled();
});

test('put photos on a map, and open them there', async ({ page }, testInfo) => {
  // The map server is not a part of this, but the gallery has to let the browser ask it.
  const pieces = [];
  await page.context().route('https://tiles.openfreemap.org/**', (route) => {
    const { pathname } = new URL(route.request().url());
    const headers = { 'Access-Control-Allow-Origin': '*' };
    if (pathname.startsWith('/styles/')) {
      return route.fulfill({ headers, json: {
        version: 8,
        sources: { land: { type: 'vector', tiles: ['https://tiles.openfreemap.org/land/{z}/{x}/{y}.pbf'], maxzoom: 14 } },
        layers: [
          { id: 'sea', type: 'background', paint: { 'background-color': '#9cc3d5' } },
          { id: 'land', type: 'fill', source: 'land', 'source-layer': 'land', paint: { 'fill-color': '#e9e4d4' } }
        ]
      } });
    }
    if (pathname.startsWith('/land/')) pieces.push(pathname);
    return route.fulfill({ headers, contentType: 'application/x-protobuf', body: Buffer.alloc(0) });
  });
  const setMap = async (name) => {
    await page.goto('/settings/map');
    await page.getByRole('radio', { name }).check();
    await button(page, 'Save').click();
    await expect(page.getByRole('status').filter({ hasText: 'Saved.' })).toBeVisible();
  };

  const [one, other] = await tiles(page).evaluateAll((links) => links.slice(0, 2).map((link) => link.dataset.photo));
  const place = async (action) => {
    await page.goto(patterns);
    await expect(tile(page, one)).toBeVisible();
    await choose(page, one, other);
    await button(page, 'Change the place').click();
    await action(page.getByRole('dialog', { name: 'Place of 2 photos' }));
    await says(page, /2 photos|Nothing had to be changed/);
  };
  // Far away from the places of the invented library.
  await place(async (dialog) => {
    await dialog.getByLabel('Town or region').fill('honolu');
    await dialog.getByRole('button', { name: /^Honolulu/ }).first().click();
  });

  // Somebody else has the gallery open while the map is chosen.
  const earlier = await page.context().newPage();
  await earlier.goto('/');
  await expect(tiles(earlier).first()).toBeVisible();
  await setMap(/OpenFreeMap/);
  await earlier.getByRole('link', { name: 'Places' }).click();
  await expect.poll(() => pieces.length).toBeGreaterThan(0);
  await earlier.close();
  pieces.length = 0;
  await page.getByRole('link', { name: 'Open the map' }).click();
  await expect.poll(() => pieces.length).toBeGreaterThan(0);
  const pin = page.getByRole('button', { name: 'Honolulu, 2 photos', exact: true });
  await expect(pin).toBeVisible();
  await picturesOf(pin.locator('img'));
  await page.screenshot({ path: testInfo.outputPath('map.png') });
  await fits(page);
  await pin.click();
  await expect(tiles(page)).toHaveCount(2);
  await expect(tile(page, one)).toBeVisible();
  await expect(tile(page, other)).toBeVisible();

  // Without a map, the names are still there.
  await setMap(/No map/);
  await page.goto('/places');
  await expect(page.getByRole('link', { name: 'Choose a map' })).toBeVisible();
  await page.getByRole('link', { name: 'Honolulu', exact: true }).click();
  await expect(tiles(page)).toHaveCount(2);

  await place((dialog) => dialog.getByRole('button', { name: 'Use the place from the file again' }).click());
  await page.goto('/places');
  await expect(page.getByRole('main').getByRole('heading').first()).toBeVisible();
  await expect(page.getByRole('link', { name: 'Honolulu', exact: true })).toHaveCount(0);
});

/** Takes a folder of the server out of the gallery again, if it is there. */
async function removeSource(page, name) {
  const folder = page.getByRole('listitem', { name });
  await page.goto('/settings/folders');
  await expect(button(page, 'Add a folder')).toBeVisible();
  await expect(page.getByText('Loading…')).toHaveCount(0);
  if (await folder.count() === 0) return;
  await folder.getByRole('button', { name: 'Remove', exact: true }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Remove', exact: true }).click();
  await expect(folder).toHaveCount(0);
}

test('add a folder of the server, leave a part of it out, and let it in again', async ({ page }, testInfo) => {
  // The invented library has a beach as well.
  const { memberships } = await (await page.request.get('/api/v1/auth/session')).json();
  const inside = `/?library=${memberships[0].library_id}&words=`;
  const names = { all: ['beach', 'cake', 'mountains', 'office'], without: ['beach', 'mountains'] };
  const found = async (expected) => {
    for (const name of names.all) {
      await page.goto(inside + name);
      if (expected.includes(name)) await expect(tiles(page)).toHaveCount(1);
      else await expect(page.getByText('No photo has all of this')).toBeVisible();
    }
  };
  const folder = page.getByRole('listitem', { name: 'Family' });
  const openChoice = async () => {
    await page.goto('/settings/folders');
    await folder.getByText('Choose folders').click();
    await expect(folder.getByRole('checkbox', { name: 'Work', exact: true })).toBeVisible();
  };

  await removeSource(page, 'Family'); // An interrupted run may have left it there.
  await button(page, 'Add a folder').click();
  await button(page, 'Family').click();
  await button(page, 'Add “Family”').click();
  await expect(folder.getByText('4 photos')).toBeVisible({ timeout: 90_000 });
  await found(names.all);

  await page.goto(`${inside}cake`);
  await tiles(page).first().focus();
  await page.keyboard.press('x');
  // A folder that is added again has what people did with its photos before, such as in an earlier run.
  const marked = button(page, 'Take out of the favourites');
  await expect(marked.or(button(page, 'Favourite'))).toBeVisible();
  if (!(await marked.isVisible())) {
    await button(page, 'Favourite').click();
    await says(page, '1 photo added to the favourites');
  }

  await openChoice();
  await folder.getByRole('checkbox', { name: 'Work', exact: true }).click();
  await page.screenshot({ path: testInfo.outputPath('folders.png') });
  await fits(page);
  await button(page, 'Save').click();
  await expect(page.getByRole('dialog').getByText('2 photos will leave the gallery')).toBeVisible();
  await button(page, 'Take them out').click();
  await expect(page.getByText('The folders are saved.')).toBeVisible();
  await found(names.without);

  await openChoice();
  await button(page, 'Folders in Work').click();
  await folder.getByRole('checkbox', { name: 'Party', exact: true }).click();
  await button(page, 'Save').click();
  await expect(page.getByText('The folders are saved.')).toBeVisible();
  await found([...names.without, 'cake']);
  await page.goto(`/favourites${inside.slice(1)}cake`);
  await expect(tiles(page)).toHaveCount(1);

  await page.goto('/folders');
  const [family, work, party] = ['Family', 'Work', 'Party'].map((name) => page.getByRole('main').getByRole('link', { name: new RegExp(`^${name}`) }));
  await expect(family.or(work).first()).toBeVisible();
  if (await family.count()) await family.click(); // If there is only this one, its page opens at once.
  await work.click();
  await party.click();
  await button(page, 'Leave this folder out').click();
  await expect(page.getByRole('dialog').getByText('1 photo will leave the gallery')).toBeVisible();
  await button(page, 'Leave it out').click();
  await says(page, '“Party” is left out');
  await button(page, 'Undo').click();
  await expect(tiles(page)).toHaveCount(1);

  await openChoice();
  await folder.getByRole('textbox', { name: 'Leave out by name' }).fill('PARTY');
  await button(page, 'Leave out').click();
  await folder.getByText('Advanced').click();
  await folder.getByRole('textbox', { name: 'Try a path' }).fill('/Work/Party/cake.png');
  await button(page, 'Try').click();
  await expect(folder.getByText('This file stays out, because of rule 3.')).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('rules.png'), fullPage: true });
  await fits(page);
  await button(page, 'Save').click();
  await expect(page.getByRole('dialog').getByRole('listitem').filter({ hasText: 'Work/Party/cake.png' })).toBeVisible();
  await button(page, 'Take them out').click();
  await expect(page.getByText('The folders are saved.')).toBeVisible();
  await found(names.without);

  await removeSource(page, 'Family');
  await found([]);
});

test('make a folder, move folders and photos, and take everything back', async ({ page }, testInfo) => {
  const place = new URL('../../var/dev/photos/Garden/', import.meta.url);
  const there = () => readdirSync(place, { recursive: true }).filter((path) => !path.startsWith('.')).sort();
  const before = ['Flowers', 'Flowers/list.txt', 'Flowers/rose.png', 'Flowers/rose.png.xmp'];
  await removeSource(page, 'Garden');
  // An interrupted run may have left the files anywhere.
  if (there().join() !== before.join()) {
    const rose = readFileSync(new URL('../../var/dev/fixtures/rose.png', import.meta.url));
    for (const name of readdirSync(place)) rmSync(new URL(encodeURIComponent(name), place), { recursive: true });
    mkdirSync(new URL('Flowers/', place), { mode: 0o700 });
    writeFileSync(new URL('Flowers/rose.png', place), rose);
    writeFileSync(new URL('Flowers/rose.png.xmp', place), 'what another program says about the rose');
    writeFileSync(new URL('Flowers/list.txt', place), 'water the roses');
  }

  const source = page.getByRole('listitem', { name: 'Garden' });
  await button(page, 'Add a folder').click();
  await button(page, 'Garden').click();
  await button(page, 'Add “Garden”').click();
  await expect(source.getByText('One photo', { exact: true })).toBeVisible({ timeout: 90_000 });
  await source.getByText('What the gallery may do here').click();
  await source.getByRole('radio', { name: 'Change files too' }).click();
  await button(page, 'Let it change files').click();
  await expect(source.getByText('The gallery may change files in this folder now.')).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('allowed.png'), fullPage: true });

  const summer = `Summer on ${testInfo.project.name}`;
  const main = page.getByRole('main');
  const dialog = page.getByRole('dialog');
  const heading = (name) => expect(page.getByRole('heading', { name, exact: true })).toBeVisible();
  const choose = async (entry) => {
    await button(page, 'More').click();
    await button(page, entry).click();
  };
  const openGarden = async () => {
    await page.goto('/folders');
    const garden = main.getByRole('link', { name: /^Garden/ });
    await expect(garden.or(main.getByRole('link', { name: /^Flowers/ })).first()).toBeVisible();
    if (await garden.count()) await garden.click(); // If there is only this one, its page opens at once.
    await heading('Garden');
  };

  await openGarden();
  await choose('New folder');
  await dialog.getByLabel('Name', { exact: true }).fill(summer);
  await button(page, 'Create').click();
  await says(page, `Folder “${summer}” created`);
  await heading(summer);
  await expect(page.getByText('There is no photo here yet')).toBeVisible();

  await openGarden();
  await main.getByRole('link', { name: /^Flowers/ }).click();
  await choose('Move');
  await dialog.getByRole('button', { name: summer, exact: true }).click();
  await page.screenshot({ path: testInfo.outputPath('move.png') });
  await button(page, `Move to “${summer}”`).click();
  await says(page, `“Flowers” is now in “${summer}”`);
  await choose('Rename');
  await dialog.getByLabel('Name', { exact: true }).fill('Roses');
  await dialog.getByRole('button', { name: 'Rename', exact: true }).click();
  await says(page, '“Flowers” is now called “Roses”');
  await heading('Roses');
  await picturesOf(tiles(page).first().locator('img'));
  await fits(page);
  const roses = (...names) => [summer, `${summer}/Roses`, ...names.map((name) => `${summer}/Roses/${name}`)];
  expect(there()).toEqual(roses('list.txt', 'rose.png', 'rose.png.xmp'));

  // What another program has written about the photo goes wherever the photo goes.
  await tiles(page).first().click();
  const viewer = page.getByRole('dialog', { name: 'Photo', exact: true });
  await viewer.getByRole('button', { name: 'Details', exact: true }).click();
  await viewer.getByRole('button', { name: 'Rename the file', exact: true }).click();
  const rename = page.getByRole('dialog', { name: 'Rename “rose.png”', exact: true });
  await rename.getByLabel('Name', { exact: true }).fill('Red rose');
  await rename.getByRole('button', { name: 'Rename', exact: true }).click();
  await says(page, 'The file is now called “Red rose.png”');
  const renamed = roses('Red rose.png', 'Red rose.png.xmp', 'list.txt');
  expect(there()).toEqual(renamed);
  await viewer.getByRole('button', { name: 'Move to another folder', exact: true }).click();
  const move = page.getByRole('dialog', { name: 'Move 1 photo', exact: true });
  await move.getByRole('button', { name: 'Garden', exact: true }).click();
  await page.screenshot({ path: testInfo.outputPath('move-photo.png') });
  await move.getByRole('button', { name: 'Move to “Garden”', exact: true }).click();
  await says(page, '1 photo moved to “Garden”, together with 1 other file');
  expect(there()).toEqual(['Red rose.png', 'Red rose.png.xmp', ...roses('list.txt')]);
  await button(page, 'Undo').click();
  await says(page, 'Everything is as it was before.');
  expect(there()).toEqual(renamed);

  // With a mouse, somebody can also drag it to a folder in the sidebar. A phone has no room for that.
  if (testInfo.project.name === 'desktop') {
    await expect(viewer).toBeHidden(); // The only photo had left the folder, and the viewer has closed.
    await expect(tiles(page)).toHaveCount(1);
    const tree = page.getByRole('navigation', { name: 'Folders', exact: true });
    await tiles(page).first().dragTo(tree.getByRole('link', { name: /^Garden/ }));
    await says(page, '1 photo moved to “Garden”, together with 1 other file');
    expect(there()).toEqual(['Red rose.png', 'Red rose.png.xmp', ...roses('list.txt')]);
    await button(page, 'Undo').click();
    await says(page, 'Everything is as it was before.');
    expect(there()).toEqual(renamed);
    await expect(tiles(page)).toHaveCount(1);
    await page.screenshot({ path: testInfo.outputPath('tree.png') });
  }

  await openGarden();
  await main.getByRole('link', { name: new RegExp(`^${summer}`) }).click();
  await choose('Move to the trash');
  await expect(dialog.getByText(/^With it go 1 photo and 1 folder, for everybody\./)).toBeVisible();
  await expect(dialog.getByText(/^2 other files go along\./)).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('trash.png') });
  await dialog.getByRole('button', { name: 'Move to the trash', exact: true }).click();
  await says(page, `“${summer}” is in the trash`);
  await heading('Garden');
  expect(there()).toEqual([]);
  await button(page, 'Undo').click();
  await says(page, 'Everything is as it was before.');
  await heading(summer);
  await main.getByRole('link', { name: /^Roses/ }).click();
  await expect(tiles(page)).toHaveCount(1);

  await page.goto('/folders/changes');
  await expect(main.getByText('Undone').first()).toBeVisible();
  for (const said of ['The file is now called “Red rose.png”', '“Flowers” is now called “Roses”', `“Flowers” is now in “${summer}”`, `Folder “${summer}” created`]) {
    const entry = main.getByRole('listitem').filter({ hasText: said }).first();
    await entry.getByRole('button', { name: `Undo: ${said}`, exact: true }).click();
    await expect(entry.getByText('Undone', { exact: true })).toBeVisible();
  }
  await page.screenshot({ path: testInfo.outputPath('changes.png') });
  await fits(page);
  expect(there()).toEqual(before);
  await openGarden();
  await main.getByRole('link', { name: /^Flowers/ }).click();
  await expect(tiles(page)).toHaveCount(1);
  await removeSource(page, 'Garden');
});

/** A server that answers like a model behind the interface of OpenAI. It sees nothing, but it knows what it is asked. */
async function model(use) {
  let colours = 0;
  const server = createServer(async (request, response) => {
    let body = '';
    for await (const part of request) body += part;
    const asked = Object.keys(JSON.parse(body).response_format.json_schema.schema.properties);
    const known = { colour: ['red', 'blue'][colours % 2], caption: 'Bright stripes from the stand-in', tags: ['Stripes'] };
    if (asked.includes('colour')) colours += 1;
    const content = JSON.stringify(Object.fromEntries(asked.map((name) => [name, known[name] ?? ''])));
    response.setHeader('Content-Type', 'application/json');
    response.end(JSON.stringify({ choices: [{ message: { content }, finish_reason: 'stop' }] }));
  });
  await new Promise((listening) => server.listen(0, '0.0.0.0', listening));
  // The gallery is in a container, where this computer has another address.
  const here = Object.values(networkInterfaces()).flat().find(({ family, internal }) => family === 'IPv4' && !internal);
  try {
    await use(`http://${here.address}:${server.address().port}/v1`);
  } finally {
    server.closeAllConnections();
    server.close();
  }
}

test('have photos described by a model of my own', async ({ page }, testInfo) => {
  const provider = page.getByRole('article', { name: 'stand-in', exact: true });
  const order = page.getByRole('listitem', { name: 'Two patterns', exact: true });
  const tidy = async () => {
    await page.goto('/settings/descriptions');
    await expect(button(page, 'Describe all photos')).toBeVisible();
    // Other orders can be there as well, and they stay.
    await expect(page.getByText('No photos are waiting to be described.').or(page.getByRole('main').getByRole('listitem')).first()).toBeVisible();
    while (await order.count()) {
      const before = await order.count();
      await order.first().getByRole('button', { name: 'Remove', exact: true }).click();
      const dialog = page.getByRole('dialog');
      const discard = dialog.getByRole('button', { name: 'Remove what is written too', exact: true });
      await ((await discard.count()) ? discard : dialog.getByRole('button', { name: 'Keep what is written', exact: true })).click();
      await expect(order).toHaveCount(before - 1);
    }
    await page.goto('/settings/ai');
    await expect(button(page, 'Connect a provider').or(button(page, 'Connect another provider'))).toBeVisible();
    if (await provider.count()) {
      await provider.getByRole('button', { name: 'Remove', exact: true }).click();
      await provider.getByRole('group').getByRole('button', { name: 'Remove', exact: true }).click();
      await expect(provider).toHaveCount(0);
    }
  };

  await tidy(); // An interrupted run may have left something.
  await model(async (address) => {
    await button(page, 'Connect a provider').or(button(page, 'Connect another provider')).click();
    await page.getByRole('radio', { name: 'A model that describes photos' }).check();
    await page.getByLabel('Address', { exact: true }).fill(address);
    await page.getByLabel('Name of the model', { exact: true }).fill('stand-in');
    await button(page, 'Connect').click();
    await expect(provider.getByText('stand-in, for descriptions')).toBeVisible();
    await page.screenshot({ path: testInfo.outputPath('model.png'), fullPage: true });
    await fits(page);

    await page.goto('/settings/library');
    // Each library shows up when its answer is there, so their order changes at first.
    const consent = page.getByRole('article', { name: 'Descriptions in Development Photos', exact: true }).getByRole('group', { name: 'Which photos may stand-in have?' });
    const uploaded = consent.getByRole('checkbox', { name: 'Uploaded photos' });
    await uploaded.check();
    await page.screenshot({ path: testInfo.outputPath('consent.png'), fullPage: true });
    await consent.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(uploaded).toBeEnabled(); // The whole form is disabled until the answer is there.
    await expect(consent.getByRole('button', { name: 'Save', exact: true })).toBeDisabled();

    await page.goto(patterns);
    await expect(tiles(page).first()).toBeVisible();
    const [one, other] = await tiles(page).evaluateAll((links) => links.slice(0, 2).map((link) => link.dataset.photo));
    await choose(page, one, other);
    if (await button(page, 'More').count()) await button(page, 'More').click();
    await page.getByRole('button', { name: 'Let a model describe them' }).or(page.getByRole('menuitem', { name: 'Let a model describe them' })).click();
    const dialog = page.getByRole('dialog', { name: 'Describe 2 photos' });
    await dialog.getByLabel('Name', { exact: true }).fill('Two patterns');
    const writer = dialog.getByLabel('Who writes it?', { exact: true });
    await writer.selectOption(await writer.getByRole('option', { name: /^stand-in/ }).getAttribute('value'));
    await page.screenshot({ path: testInfo.outputPath('order.png') });
    await dialog.getByRole('button', { name: 'Start', exact: true }).click();
    await says(page, '“Two patterns” is in the queue.');

    await page.goto('/settings/descriptions');
    await expect(order.getByText('2 of 2 photos described')).toBeVisible();
    await page.screenshot({ path: testInfo.outputPath('queue.png'), fullPage: true });
    await fits(page);
    await order.getByRole('link', { name: 'Results', exact: true }).click();
    await expect(page.getByText('Bright stripes from the stand-in')).toHaveCount(2);
    await picturesOf(page.getByRole('main').getByRole('listitem').locator('img'));
    await page.screenshot({ path: testInfo.outputPath('results.png'), fullPage: true });

    // What the model has written finds the photos.
    await page.goto('/?words=stripes');
    await expect(tiles(page)).toHaveCount(2);
    await tile(page, one).click();
    await button(page, 'Details').click();
    const photo = page.getByRole('dialog', { name: 'Photo', exact: true });
    await photo.getByText('Description by AI', { exact: true }).click();
    await expect(photo.getByText('Bright stripes from the stand-in')).toBeVisible();
  });
  await tidy();
  await page.goto('/?words=stripes');
  await expect(page.getByText('No photo has all of this')).toBeVisible();
});

// The faces come with "make dev-seed PHOTOS=1000".
test('find people, give somebody a name, and take it back', async ({ page }, testInfo) => {
  const find = async (wanted) => {
    await page.goto('/settings/faces');
    const choice = page.getByRole('radio', { name: wanted ? /^Yes, with the built-in model/ : /^No/ });
    await expect(choice).toBeEnabled();
    if (!(await choice.isChecked())) await choice.click();
    await expect(choice).toBeEnabled();
    await expect(choice).toBeChecked();
  };
  const one = page.getByRole('link', { name: /^Person 1 / }).first();
  await find(true);
  await page.goto('/people');
  await expect(one.or(page.getByRole('heading', { name: 'Nobody has been found yet' }))).toBeVisible();
  if (!process.env.CI && !(await one.count())) {
    await find(false);
    test.skip(true, 'nobody is in the photos');
  }
  await picturesOf(one.locator('img'));
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('people.png') });

  const name = `Ola on ${testInfo.project.name}`;
  const named = page.getByRole('link', { name: new RegExp(`^${name} `) });
  await page.getByRole('button', { name: /^Somebody without a name/ }).first().click();
  const dialog = page.getByRole('dialog', { name: 'Who is this?' });
  await picturesOf(dialog.locator('img'));
  await page.screenshot({ path: testInfo.outputPath('name.png') });
  await dialog.getByLabel('Name', { exact: true }).fill(name);
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await says(page, `${name} has a name now.`);
  await button(page, 'Undo').click();
  await says(page, 'Everything is as it was before.');
  await page.keyboard.press('Escape');
  await expect(dialog).toHaveCount(0);
  await expect(named).toHaveCount(0);

  // Two groups become one person, and are two again.
  await button(page, 'Choose').click();
  const choices = page.getByRole('button', { name: /^Choose: Without a name/ });
  const groups = await choices.count();
  await choices.nth(0).click();
  await choices.nth(1).click();
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('choose.png') });
  await button(page, 'Same person').click();
  await dialog.getByRole('button', { name: 'Name later', exact: true }).click();
  await says(page, 'All photos are together now: Without a name');
  await expect(page.getByRole('button', { name: /^Somebody without a name/ })).toHaveCount(groups - 1);
  await button(page, 'Undo').click();
  await says(page, 'Everything is as it was before.');
  await expect(page.getByRole('button', { name: /^Somebody without a name/ })).toHaveCount(groups);

  await one.click();
  await expect(page.getByRole('heading', { name: 'Person 1', exact: true })).toBeVisible();
  await picturesOf(tiles(page).first().locator('img'));
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('person.png') });

  await page.goto('/');
  await expect(tiles(page).first()).toBeVisible();
  const field = page.getByRole('combobox', { name: 'Search' });
  await field.focus();
  await field.fill('Person 1');
  await page.getByRole('option', { name: /^Person 1 / }).first().click();
  await expect(page.getByRole('link', { name: /^Remove Person 1/ })).toBeVisible();
  await tiles(page).first().click();
  const viewer = page.getByRole('dialog', { name: 'Photo', exact: true });
  await viewer.getByRole('button', { name: 'Details', exact: true }).click();
  await expect(viewer.getByRole('link', { name: 'Person 1', exact: true })).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('who.png') });

  // Nobody is in a pattern, so the gallery finds a face there only if somebody marks one.
  const missed = `Ida on ${testInfo.project.name}`;
  const marked = viewer.getByRole('link', { name: missed, exact: true });
  const cutOut = viewer.getByRole('listitem').filter({ has: page.getByRole('link', { name: missed, exact: true }) }).locator('img[src*="/api/v1/faces/"]');
  const showDetails = async () => {
    await expect(viewer.getByRole('button', { name: 'Details', exact: true })).toBeVisible();
    if (!(await viewer.getByRole('complementary').count())) await viewer.getByRole('button', { name: 'Details', exact: true }).click();
  };
  await page.goto(patterns);
  await tiles(page).first().click();
  await showDetails();
  await viewer.getByRole('button', { name: 'Mark somebody', exact: true }).click();
  const stage = await viewer.locator('.stage').boundingBox();
  await page.mouse.click(stage.x + stage.width / 2, stage.y + stage.height / 2);
  await page.screenshot({ path: testInfo.outputPath('mark.png') });
  await viewer.getByRole('button', { name: 'Who is this?', exact: true }).click();
  await dialog.getByLabel('Name', { exact: true }).fill(missed);
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await says(page, `${missed} is marked in this photo.`);
  await expect(marked).toBeVisible();
  // The page cuts the face out of the photo until the gallery has done it.
  await expect(async () => {
    await page.reload();
    await showDetails();
    await expect(cutOut).toHaveCount(1, { timeout: 2000 });
  }).toPass();
  await picturesOf(cutOut);
  await page.screenshot({ path: testInfo.outputPath('marked.png') });
  // It was somebody else, and the other one is in the photo without a face.
  const right = `Eva on ${testInfo.project.name}`;
  await viewer.getByRole('button', { name: `Change or remove ${missed}`, exact: true }).click();
  await page.screenshot({ path: testInfo.outputPath('change-person.png') });
  await dialog.getByLabel('Name', { exact: true }).fill(right);
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await says(page, `This is ${right} now.`);
  await expect(marked).toHaveCount(0);
  await viewer.getByRole('button', { name: 'Mark somebody', exact: true }).click();
  await viewer.getByRole('button', { name: 'Their face cannot be seen', exact: true }).click();
  const unseen = page.getByRole('dialog', { name: 'Who is in this photo?' });
  await page.screenshot({ path: testInfo.outputPath('without-a-face.png') });
  await unseen.getByLabel('Name', { exact: true }).fill(missed);
  await unseen.getByRole('button', { name: 'Save', exact: true }).click();
  await says(page, `${missed} added to 1 photo`);
  await expect(marked).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('both.png') });
  for (const somebody of [right, missed]) {
    await viewer.getByRole('button', { name: `Change or remove ${somebody}`, exact: true }).click();
    await dialog.getByRole('button', { name: `Remove the mark for ${somebody}`, exact: true }).click();
    await says(page, `The mark for ${somebody} is gone.`);
    await expect(viewer.getByRole('link', { name: somebody, exact: true })).toHaveCount(0);
  }

  await find(false);
  await page.goto('/');
  await expect(tiles(page).first()).toBeVisible();
  await expect(page.getByRole('link', { name: 'People', exact: true })).toHaveCount(0);
});

test('nobody sees a photo after signing out', async ({ page }) => {
  const picture = await tiles(page).first().locator('img').evaluate((image) => image.currentSrc);
  await button(page, 'Your account').click();
  await button(page, 'Sign out').click();
  await expect(page.getByLabel('Username', { exact: true })).toBeVisible();
  expect((await page.request.get(picture)).status()).toBe(401);
});
