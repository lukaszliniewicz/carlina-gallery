import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { expect, it, vi } from 'vitest';
import Copy from './Copy.svelte';

it('says that it has copied only for the text that was copied', async () => {
  const user = userEvent.setup();
  let done = () => {};
  const write = vi.spyOn(navigator.clipboard, 'writeText').mockImplementation(() => new Promise((resolve) => (done = resolve)));
  const { rerender } = render(Copy, { text: 'one' });
  await user.click(screen.getByRole('button', { name: 'Copy' }));
  await rerender({ text: 'two' });
  done();
  await new Promise((resolve) => setTimeout(resolve, 20));
  expect(write).toHaveBeenCalledWith('one');
  expect(screen.getByRole('button').textContent).toBe('Copy');
  await rerender({ text: 'one' });
  await waitFor(() => expect(screen.getByRole('button').textContent).toBe('Copied'));
});
