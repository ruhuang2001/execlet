import type { Execution } from './types.js';

export interface SandboxErrorDetails {
  statusCode?: number;
  execution?: Execution | Pick<Execution, 'id' | 'sandbox_id'>;
  idempotencyKey?: string;
  resumeOffset?: number;
  cause?: unknown;
}

export class SandboxError extends Error {
  readonly code: string;
  readonly statusCode: number;
  readonly execution: SandboxErrorDetails['execution'];
  readonly idempotencyKey: string | undefined;
  readonly resumeOffset: number | undefined;

  constructor(code: string, message: string, details: SandboxErrorDetails = {}) {
    super(message, { cause: details.cause });
    this.name = 'SandboxError';
    this.code = code;
    this.statusCode = details.statusCode ?? 0;
    this.execution = details.execution;
    this.idempotencyKey = details.idempotencyKey;
    this.resumeOffset = details.resumeOffset;
  }

  get retryable(): boolean {
    return this.code !== 'callback' && this.code !== 'stream' &&
      (this.code === 'transport' || retryableStatus(this.statusCode));
  }
}

export function retryableStatus(status: number): boolean {
  return [429, 500, 502, 503, 504].includes(status);
}

export function canceled(signal: AbortSignal): SandboxError {
  return new SandboxError('canceled', 'sandbox: request aborted', { cause: signal.reason });
}

export function checkSignal(signal?: AbortSignal): void {
  if (signal?.aborted) throw canceled(signal);
}

export function transportError(cause: unknown): SandboxError {
  return cause instanceof SandboxError ? cause :
    new SandboxError('transport', 'sandbox: request or response stream failed', { cause });
}

export function statusError(status: number, text: string, startSandboxID?: string): SandboxError {
  let payload: { code?: unknown; message?: unknown; execution_id?: unknown } = {};
  try {
    const value: unknown = JSON.parse(text);
    if (value && typeof value === 'object') payload = value;
  } catch {
    if (startSandboxID !== undefined && status === 502 && text) payload.message = text;
  }
  const code = typeof payload.code === 'string' ? payload.code : 'http_error';
  const message = typeof payload.message === 'string' ? payload.message : 'sandbox: unexpected HTTP status ' + status;
  const details: SandboxErrorDetails = { statusCode: status };
  if (startSandboxID !== undefined && (status === 502 || status === 503)) {
    const id = typeof payload.execution_id === 'string' && payload.execution_id.trim() ? payload.execution_id :
      status === 502 ? /\bretained execution ([\w-]+)\b/.exec(message)?.[1] : undefined;
    if (id) details.execution = { id, sandbox_id: startSandboxID };
  }
  return new SandboxError(code, message, details);
}
