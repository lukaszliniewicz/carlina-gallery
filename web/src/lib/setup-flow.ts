import type { BootstrapStatus } from './bootstrap';

export type SetupPhase = 'checking' | 'claim' | 'claimed' | 'closed' | 'unavailable';

export function setupPhaseForStatus(status: BootstrapStatus): SetupPhase {
  // An anonymous browser receives `unavailable` to avoid disclosing whether a
  // usable proof exists. It can still present a proof form safely; a failed
  // claim transitions to the explicit unavailable state.
  if (status.state === 'unavailable') return 'claim';
  return status.state;
}

export function setupPhaseAfterAdministratorFailure(status: BootstrapStatus): SetupPhase {
	return status.state;
}

export function setupRouteForLocation(pathname: string, search = '', hash = ''): 'setup' | 'application' {
	return pathname === '/setup' && search === '' && hash === '' ? 'setup' : 'application';
}

export function passwordMismatchMessage(password: string, confirmation: string): string {
  if (password.length > 0 && confirmation.length > 0 && password !== confirmation) {
    return 'The passwords do not match.';
  }
  return '';
}
