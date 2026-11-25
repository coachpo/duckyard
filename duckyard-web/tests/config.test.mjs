import assert from 'node:assert/strict'
import test from 'node:test'
import { applyConfigTextEdit, ConfigTextHistory, configInputValue, configTextForTextarea, decodeConfigResponse, encodeConfigRequest, replaceConfigText } from '../src/config.ts'

test('decodes integer defaults and instance values without changing other JSON types', () => {
  const catalog = decodeConfigResponse(`[{
    "spec": {
      "config": [{"key":"EXACT","type":"integer","default":9223372036854775807}],
      "resources": {"cpuLimit":0.25}
    }
  }]`)
  assert.equal(catalog[0].spec.config[0].default, '9223372036854775807')
  assert.equal(catalog[0].spec.resources.cpuLimit, 0.25)

  const instance = decodeConfigResponse(`{
    "revision":7,
    "configFields":[
      {"key":"EXACT","type":"integer","default":9.223372036854775807e18},
      {"key":"TEXT","type":"string"},
      {"key":"FLAG","type":"boolean"}
    ],
    "config":{"EXACT":-9223372036854775808,"TEXT":"9007199254740993","FLAG":false}
  }`)
  assert.deepEqual(instance.config, { EXACT: '-9223372036854775808', TEXT: '9007199254740993', FLAG: false })
  assert.equal(instance.configFields[0].default, '9223372036854775807')
  assert.equal(instance.revision, 7)
})

test('writes exact JSON integers while distinguishing empty, false, and omitted config', () => {
  const fields = [
    { key: 'EXACT', type: 'integer' },
    { key: 'TEXT', type: 'string' },
    { key: 'FLAG', type: 'boolean' },
    { key: 'CHOICE', type: 'enum', options: ['', 'some'] },
    { key: 'UNSET', type: 'boolean' },
  ]
  const body = encodeConfigRequest({
    expectedRevision: 7,
    config: { EXACT: '9223372036854775807', TEXT: '', FLAG: false, CHOICE: '' },
  }, fields)
  assert.equal(body, '{"expectedRevision":7,"config":{"EXACT":9223372036854775807,"TEXT":"","FLAG":false,"CHOICE":""}}')
  assert.equal(encodeConfigRequest({ config: { EXACT: '-9223372036854775808' } }, fields), '{"config":{"EXACT":-9223372036854775808}}')
  assert.throws(() => encodeConfigRequest({ config: { EXACT: '9223372036854775808' } }, fields), /signed 64-bit integer/)
  assert.throws(() => encodeConfigRequest({ config: { EXACT: '1.5' } }, fields), /signed 64-bit integer/)
})

test('clearing an optional path omits it from install and config requests', () => {
  const fields = [{ key: 'DATA_PATH', type: 'path' }, { key: 'TEXT', type: 'string' }]
  const config = {
    DATA_PATH: configInputValue(fields[0], ''),
    TEXT: configInputValue(fields[1], ''),
  }
  assert.equal(encodeConfigRequest({ config }, fields), '{"config":{"TEXT":""}}')
  config.DATA_PATH = configInputValue(fields[0], '/data')
  assert.equal(encodeConfigRequest({ config }, fields), '{"config":{"DATA_PATH":"/data","TEXT":""}}')
  assert.equal(configInputValue(fields[0], '', '/data'), '')
})

test('keeps untouched LF, CRLF, and CR through textarea edits around UTF-16 characters', () => {
  const raw = '😀left\r\n中segment\r📦right\n終'
  const shown = configTextForTextarea(raw)
  assert.equal(shown, '😀left\n中segment\n📦right\n終')
  assert.equal(applyConfigTextEdit(raw, shown.replace('segment', '編集')), '😀left\r\n中編集\r📦right\n終')
  assert.equal(applyConfigTextEdit(raw, shown.replace('😀', '😎')), '😎left\r\n中segment\r📦right\n終')
  assert.equal(applyConfigTextEdit(raw, shown), raw)

  const start = shown.indexOf('📦')
  assert.equal(
    replaceConfigText(raw, start, start + '📦'.length, '🦆\r\n新'),
    '😀left\r\n中segment\r🦆\r\n新right\n終',
  )
})

test('keeps distinct visible newlines when a replacement brings CR and LF together', () => {
  const entered = applyConfigTextEdit('before\rafter', 'before\n\nafter')
  assert.equal(configTextForTextarea(entered), 'before\n\nafter')
  assert.ok(entered.startsWith('before\r\r'))

  const pasted = replaceConfigText('a\nb', 0, 1, 'x\r')
  assert.equal(configTextForTextarea(pasted), 'x\n\nb')
  assert.ok(pasted.endsWith('\n\nb'))
})

test('uses the browser caret to delete the intended adjacent LF or CRLF', () => {
  const raw = 'a\r\n\nb'
  const visible = 'a\nb'
  assert.equal(applyConfigTextEdit(raw, visible, {
    inputType: 'deleteContentBackward', start: 2, end: 2, caret: 1,
  }), 'a\nb')
  assert.equal(applyConfigTextEdit(raw, visible, {
    inputType: 'deleteContentForward', start: 2, end: 2, caret: 2,
  }), 'a\r\nb')
  assert.equal(applyConfigTextEdit('a\n\r\nb', visible, {
    inputType: 'deleteContentForward', start: 1, end: 1, caret: 1,
  }), 'a\r\nb')
})

test('uses the pre-edit selection for deletion and replacement', () => {
  const raw = '😀a\r\n\nb'
  assert.equal(applyConfigTextEdit(raw, '😀a\nb', {
    inputType: 'deleteByCut', start: 3, end: 4, caret: 3,
  }), '😀a\nb')
  assert.equal(applyConfigTextEdit(raw, '😀a\n\nb', {
    inputType: 'insertLineBreak', start: 3, end: 4, caret: 4,
  }), '😀a\n\nb')
})

test('falls back to the visible edit when browser metadata does not reconstruct it', () => {
  assert.equal(applyConfigTextEdit('a\r\nb', 'a\nb!', {
    inputType: 'insertText', start: 0, end: 0, caret: 1,
  }), 'a\r\nb!')
})

test('undo and redo restore exact mixed line endings', () => {
  const history = new ConfigTextHistory()
  const original = '😀a\r\n\nb'
  const edited = history.update(original, '😀a\nb',
    { inputType: 'deleteContentBackward', caret: 3 }, { start: 4, end: 4 })
  assert.equal(edited, '😀a\nb')
  const undone = history.update(edited, '😀a\n\nb', { inputType: 'historyUndo', caret: 4 })
  assert.equal(undone, original)
  assert.equal(history.update(undone, '😀a\nb', { inputType: 'historyRedo', caret: 3 }), edited)
})

test('one grouped undo and redo can span several raw edits', () => {
  const history = new ConfigTextHistory()
  const original = 'a\r\n\nb'
  const first = history.update(original, 'a\nb',
    { inputType: 'deleteContentBackward', caret: 1 }, { start: 2, end: 2 })
  const second = history.update(first, 'ax\nb',
    { inputType: 'insertText', caret: 2 }, { start: 1, end: 1 })
  assert.equal(second, 'ax\nb')
  const undone = history.update(second, 'a\n\nb', { inputType: 'historyUndo', caret: 2 })
  assert.equal(undone, original)
  assert.equal(history.update(undone, 'ax\nb', { inputType: 'historyRedo', caret: 2 }), second)
})

test('the native undo caret distinguishes past edits with identical displayed text', () => {
  const history = new ConfigTextHistory()
  const original = 'a\r\nb'
  const deleted = history.update(original, 'ab',
    { inputType: 'deleteContentBackward', caret: 1 }, { start: 2, end: 2 })
  const added = history.update(deleted, 'a\nb',
    { inputType: 'insertLineBreak', caret: 2 }, { start: 1, end: 1 })
  const edited = history.update(added, 'a\nbx',
    { inputType: 'insertText', caret: 4 }, { start: 3, end: 3 })
  assert.equal(history.update(edited, 'a\nb', { inputType: 'historyUndo', caret: 3 }), 'a\nb')
})

test('an ambiguous native undo can keep the exact history of earlier line endings', () => {
  const history = new ConfigTextHistory()
  const original = 'a\r\nb'
  const deleted = history.update(original, 'ab',
    { inputType: 'deleteContentBackward', caret: 1 }, { start: 2, end: 2 })
  const added = history.update(deleted, 'a\nb',
    { inputType: 'insertLineBreak', caret: 2 }, { start: 1, end: 1 })
  const edited = history.update(added, 'a\nxb',
    { inputType: 'insertText', caret: 3 }, { start: 2, end: 2 })
  const firstUndo = history.update(edited, 'a\nb', { inputType: 'historyUndo', caret: 2 })
  assert.equal(firstUndo, 'a\nb')
  const secondUndo = history.update(firstUndo, 'ab', { inputType: 'historyUndo', caret: 1 })
  assert.equal(secondUndo, 'ab')
  assert.equal(history.update(secondUndo, 'a\nb', { inputType: 'historyUndo', caret: 2 }), original)
})
