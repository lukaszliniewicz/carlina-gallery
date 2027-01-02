// Stand-ins for the browser features which jsdom lacks.
import { cleanup } from '@testing-library/svelte';
import { afterEach, beforeEach, vi } from 'vitest';
import { session } from '../lib/session.svelte';
import { assertNoUnexpectedRequests } from './fake-server';

class SilentObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
  takeRecords() {
    return [];
  }
}

beforeEach(() => {
  vi.stubGlobal('ResizeObserver', SilentObserver);
  vi.stubGlobal('IntersectionObserver', SilentObserver);
  vi.stubGlobal('matchMedia', (media: string) => ({
    media,
    matches: false,
    addEventListener() {},
    removeEventListener() {}
  }));
  vi.stubGlobal('scrollTo', () => {});
  // Without a layout every element is 0 pixels wide, and the timeline draws nothing useful.
  vi.spyOn(Element.prototype, 'clientWidth', 'get').mockReturnValue(1000);
  Element.prototype.scrollIntoView = () => {};
  Element.prototype.scrollTo = () => {};
  HTMLDialogElement.prototype.showModal = function () {
    this.open = true;
  };
  HTMLDialogElement.prototype.close = function () {
    if (!this.open) return;
    this.open = false;
    this.dispatchEvent(new Event('close'));
  };
  HTMLElement.prototype.hidePopover = () => {};
  window.history.replaceState({}, '', '/');
});

// Popovers: a button with `popovertarget` reports the change, as a browser would.
document.addEventListener('click', (event) => {
  const button = (event.target as Element).closest?.('[popovertarget]');
  if (!button) return;
  const panel = document.getElementById(button.getAttribute('popovertarget') ?? '');
  if (!panel) return;
  const hide = button.getAttribute('popovertargetaction') === 'hide' || panel.dataset.open === 'true';
  panel.dataset.open = String(!hide);
  // jsdom hides every popover, so an open one needs showing for role queries to see into it.
  panel.style.display = hide ? '' : 'block';
  panel.dispatchEvent(Object.assign(new Event('toggle'), { newState: hide ? 'closed' : 'open' }));
});

afterEach(() => {
  cleanup();
  // There is one session for the whole page, and every test opens the page anew.
  Object.assign(session, { phase: 'opening', config: undefined, current: undefined, expired: false });
  localStorage.clear();
  sessionStorage.clear();
  assertNoUnexpectedRequests();
});
