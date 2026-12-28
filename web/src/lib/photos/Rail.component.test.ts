import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { expect, it, vi } from 'vitest';
import Rail from './Rail.svelte';

it('leads through the last months too, which all have the end of the page as their place', async () => {
  const marks = [['2026-12', 0], ['2026-11', 0.5], ['2026-10', 1], ['2026-09', 1], ['2026-08', 1]].map(([month, at]) => ({ month: String(month), at: Number(at) }));
  const onmonth = vi.fn((month: string) => void page.rerender({ at: marks.find((mark) => mark.month === month)!.at }));
  const page = render(Rail, { marks, at: 0, pixel: 0.001, onmove: vi.fn(), onmonth });
  const rail = screen.getByRole('slider');
  rail.focus();
  await userEvent.setup().keyboard('{End}{ArrowUp}{ArrowUp}{ArrowUp}{ArrowUp}');
  expect(onmonth.mock.calls.flat()).toEqual(['2026-08', '2026-09', '2026-10', '2026-11', '2026-12']);
  // Whoever scrolls there sees the last one, as before.
  await page.rerender({ at: 1 });
  expect(rail.getAttribute('aria-valuetext')).toBe('August 2026');
});

it('forgets the month of the keys when somebody scrolls away, and shows its name until then', async () => {
  const marks = [['2026-12', 0], ['2026-11', 0.5], ['2026-10', 1], ['2026-09', 1], ['2026-08', 1]].map(([month, at]) => ({ month: String(month), at: Number(at) }));
  const onmonth = vi.fn((month: string) => void page.rerender({ at: marks.find((mark) => mark.month === month)!.at }));
  const page = render(Rail, { marks, at: 0, pixel: 0.001, onmove: vi.fn(), onmonth });
  const rail = screen.getByRole('slider');
  // The test environment does not know that the keyboard has led here.
  vi.spyOn(rail, 'matches').mockReturnValue(true);
  rail.focus();
  await userEvent.setup().keyboard('{End}{ArrowUp}');
  expect(rail.getAttribute('aria-valuetext')).toBe('September 2026');
  expect(rail.querySelector('.name')!.textContent).toBe('September 2026');
  await page.rerender({ at: 0.5 });
  expect(rail.getAttribute('aria-valuetext')).toBe('November 2026');
  await page.rerender({ at: 1 });
  expect(rail.getAttribute('aria-valuetext')).toBe('August 2026');
});
