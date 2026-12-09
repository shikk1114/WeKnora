// Cadence for the page-level "定时同步" poll. Kept dependency-free so it can be
// unit tested without the API layer.
export const DATASOURCE_POLL_MS = 60_000
export const DATASOURCE_POLL_MS_LOCAL_FOLDER = 30_000

interface PollableDataSource {
  type?: string
}

export function datasourcePollIntervalMs(sources: readonly PollableDataSource[]): number {
  return sources.some((source) => source?.type === 'local_folder')
    ? DATASOURCE_POLL_MS_LOCAL_FOLDER
    : DATASOURCE_POLL_MS
}
