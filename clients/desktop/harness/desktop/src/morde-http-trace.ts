// Request headers and server-side tracing are independent of terminal logging.
export function shouldLogMordeHTTPTrace(status: number, debug: string | undefined): boolean {
  return debug === "1" || status === 0 || status >= 400;
}
