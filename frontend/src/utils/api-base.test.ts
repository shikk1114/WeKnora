import assert from 'node:assert/strict'
import test from 'node:test'

import {
  getDesktopApiBaseUrl,
  getDesktopUploadTransport,
  resetDesktopApiBaseCache,
  resolveDesktopApiBase,
  resolveUploadUrl,
} from './api-base.ts'

/**
 * 上传地址解析（B8/UP-1）。
 *
 * 桌面壳里 multipart 必须直连内嵌端口：Wails 只拦截 wails.localhost，
 * 交给自己资源服务转发的那条路会让 WebView2 丢掉请求体，落到后端的
 * 文件是 0 字节。这里锁住三件事：web 形态不动、桌面形态改写成绝对地
 * 址、回退开关能退回旧行为。
 */

const injectedBase = 'http://127.0.0.1:59243/api/v1'

const withWindow = async <T>(
  value: Record<string, unknown>,
  fn: () => T | Promise<T>,
): Promise<T> => {
  const previous = (globalThis as { window?: unknown }).window
  ;(globalThis as { window?: unknown }).window = value
  try {
    // 必须 await：异步体里还要读 window，提前还原会让绑定回退路径拿到 undefined。
    return await fn()
  } finally {
    if (previous === undefined) delete (globalThis as { window?: unknown }).window
    else (globalThis as { window?: unknown }).window = previous
    resetDesktopApiBaseCache()
  }
}

test('web 形态（没有注入值）保持相对路径', async () => {
  await withWindow({}, async () => {
    assert.equal(getDesktopApiBaseUrl(), '')
    assert.equal(getDesktopUploadTransport(), 'direct')
    assert.equal(await resolveUploadUrl('/api/v1/knowledge-bases/kb/knowledge/file'), '/api/v1/knowledge-bases/kb/knowledge/file')
  })
})

test('桌面形态把上传地址改写为内嵌端口的绝对地址', async () => {
  await withWindow({ __WEKNORA_API_BASE__: injectedBase }, async () => {
    assert.equal(getDesktopApiBaseUrl(), injectedBase)
    assert.equal(
      await resolveUploadUrl('/api/v1/knowledge-bases/kb/knowledge/file'),
      `${injectedBase}/knowledge-bases/kb/knowledge/file`,
    )
    // 前缀只剥一次，不产生 /api/v1/api/v1。
    assert.equal(
      await resolveUploadUrl('/api/v1/sessions/transcriptions'),
      `${injectedBase}/sessions/transcriptions`,
    )
  })
})

test('注入值末尾多余斜杠会被去掉', async () => {
  await withWindow({ __WEKNORA_API_BASE__: `${injectedBase}//` }, async () => {
    assert.equal(
      await resolveUploadUrl('/api/v1/skills/catalog'),
      `${injectedBase}/skills/catalog`,
    )
  })
})

test('upload_transport=proxy 时退回旧的代理路径', async () => {
  await withWindow({ __WEKNORA_API_BASE__: injectedBase, __WEKNORA_UPLOAD_TRANSPORT__: 'proxy' }, async () => {
    assert.equal(getDesktopUploadTransport(), 'proxy')
    assert.equal(await resolveUploadUrl('/api/v1/knowledge-bases/kb/knowledge/file'), '/api/v1/knowledge-bases/kb/knowledge/file')
  })
})

test('注入缺失时退回绑定 GetAPIBaseURL()', async () => {
  const window = {
    go: { main: { App: { GetAPIBaseURL: () => Promise.resolve(`${injectedBase}/`) } } },
  }
  await withWindow(window, async () => {
    assert.equal(await resolveDesktopApiBase(), injectedBase)
    assert.equal(
      await resolveUploadUrl('/api/v1/sessions/transcriptions'),
      `${injectedBase}/sessions/transcriptions`,
    )
  })
})

test('后端未就绪（绑定返回空串）时不缓存，下一次还能拿到地址', async () => {
  let answer = ''
  const window = { go: { main: { App: { GetAPIBaseURL: () => Promise.resolve(answer) } } } }
  await withWindow(window, async () => {
    assert.equal(await resolveDesktopApiBase(), '')
    assert.equal(await resolveUploadUrl('/api/v1/skills/catalog'), '/api/v1/skills/catalog')
    answer = injectedBase
    assert.equal(await resolveDesktopApiBase(), injectedBase)
  })
})

test('已是绝对地址时原样返回', async () => {
  await withWindow({ __WEKNORA_API_BASE__: injectedBase }, async () => {
    const absolute = 'https://example.com/api/v1/knowledge-bases/kb/knowledge/file'
    assert.equal(await resolveUploadUrl(absolute), absolute)
  })
})
