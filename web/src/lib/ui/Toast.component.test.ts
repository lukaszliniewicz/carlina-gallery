import { fireEvent, render, screen } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { message } from './message.svelte';
import Toast from './Toast.svelte';

it('waits while the keyboard is on one of its buttons, also when the pointer goes away', async () => {
  vi.useFakeTimers();
  render(Toast);
  message.say('12 photos moved to the trash', { label: 'Undo', run: () => {} });
  await vi.advanceTimersByTimeAsync(1000);
  const undo = screen.getByRole('button', { name: 'Undo' });
  undo.focus();
  await fireEvent.pointerEnter(undo.parentElement!);
  await fireEvent.pointerLeave(undo.parentElement!);
  await vi.advanceTimersByTimeAsync(20_000);
  expect(message.text).toBe('12 photos moved to the trash');
  undo.blur();
  await vi.advanceTimersByTimeAsync(11_000);
  expect(message.text).toBe('');
  vi.useRealTimers();
});

it('says once to those who only listen that something is under way', async () => {
  render(Toast);
  const status = screen.getByRole('status');
  message.work('1,000 of 3,000 photos done', 1 / 3);
  expect(await screen.findByText('1,000 of 3,000 photos done')).toBeTruthy();
  expect(status.textContent?.trim()).toBe('Saving…');
  message.work('2,000 of 3,000 photos done', 2 / 3);
  expect(await screen.findByText('2,000 of 3,000 photos done')).toBeTruthy();
  expect(status.textContent?.trim()).toBe('Saving…');
  message.close();
});
