export type ReadinessCheck = {
  name: string;
  status: 'ok' | 'error';
  message?: string;
};

export type ReadinessReport = {
  status: 'ready' | 'not_ready';
  checked_at?: string;
  checks: ReadinessCheck[];
};

export type Fetcher = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

export async function getReadiness(fetcher: Fetcher = fetch): Promise<ReadinessReport> {
  const controller = new AbortController();
  const timeout = globalThis.setTimeout(() => controller.abort(), 5_000);

  try {
    const response = await fetcher('/api/v1/health/ready', {
      headers: { Accept: 'application/json' },
      signal: controller.signal
    });
    const payload: unknown = await response.json();
    if (!isReadinessReport(payload)) {
      throw new Error(`Unexpected readiness response (${response.status})`);
    }
    return payload;
  } finally {
    globalThis.clearTimeout(timeout);
  }
}
function isReadinessReport(value: unknown): value is ReadinessReport {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<ReadinessReport>;
  return (
    (candidate.status === 'ready' || candidate.status === 'not_ready') &&
    Array.isArray(candidate.checks)
  );
}
