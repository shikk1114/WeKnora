import assert from 'node:assert/strict'
import test from 'node:test'

import {
  DATASOURCE_POLL_MS,
  DATASOURCE_POLL_MS_LOCAL_FOLDER,
  datasourcePollIntervalMs,
} from './datasourcePollInterval'

test('poll default is 60s for cloud-only knowledge bases', () => {
  assert.equal(datasourcePollIntervalMs([]), DATASOURCE_POLL_MS)
  assert.equal(
    datasourcePollIntervalMs([{ type: 'notion' }, { type: 'feishu' }]),
    DATASOURCE_POLL_MS,
  )
})

test('poll tightens to 30s only when a local folder source is present', () => {
  assert.equal(
    datasourcePollIntervalMs([{ type: 'notion' }, { type: 'local_folder' }]),
    DATASOURCE_POLL_MS_LOCAL_FOLDER,
  )
  assert.equal(DATASOURCE_POLL_MS, 60_000)
  assert.equal(DATASOURCE_POLL_MS_LOCAL_FOLDER, 30_000)
})
