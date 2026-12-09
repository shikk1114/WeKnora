import assert from 'node:assert/strict'
import test from 'node:test'

import {
  DEFAULT_SCHEDULE,
  LOCAL_FOLDER_DEFAULT_SCHEDULE,
  SHARED_SCHEDULE_PRESETS,
  isMinuteLevelSchedule,
  schedulePresetsFor,
} from './datasourceSchedulePresets'

test('local folder exposes 1/5/10 minute presets plus the shared cadences', () => {
  const keys = schedulePresetsFor('local_folder').map((p) => p.key)
  assert.deepEqual(keys.slice(0, 3), ['schedule1min', 'schedule5min', 'schedule10min'])
  assert.deepEqual(keys.slice(3), SHARED_SCHEDULE_PRESETS.map((p) => p.key))
  assert.equal(LOCAL_FOLDER_DEFAULT_SCHEDULE, '0 */5 * * * *')
})

test('cloud connectors keep the 30-minute floor and default to 6 hours', () => {
  const presets = schedulePresetsFor('notion')
  assert.equal(presets[0].key, 'schedule30min')
  assert.equal(presets.length, SHARED_SCHEDULE_PRESETS.length)
  assert.equal(DEFAULT_SCHEDULE, '0 0 */6 * * *')
})

test('minute-level detection covers exactly the three local presets', () => {
  assert.equal(isMinuteLevelSchedule('0 * * * * *'), true)
  assert.equal(isMinuteLevelSchedule('0 */5 * * * *'), true)
  assert.equal(isMinuteLevelSchedule('0 */10 * * * *'), true)
  assert.equal(isMinuteLevelSchedule('0 */30 * * * *'), false)
  assert.equal(isMinuteLevelSchedule('0 0 */6 * * *'), false)
})
