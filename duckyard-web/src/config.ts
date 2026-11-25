import { isLosslessNumber, parse, splitNumber, stringify } from 'lossless-json'

export type ConfigValue = string | boolean
export type Config = Partial<Record<string, ConfigValue>>

type ConfigDocument = {
  spec?: { config?: ConfigField[] }
  configFields?: ConfigField[]
  config?: Record<string, unknown>
}

export interface ConfigField {
  key: string
  type: 'string' | 'integer' | 'boolean' | 'enum' | 'password' | 'secret' | 'path'
  label?: string
  description?: string
  default?: ConfigValue
  required?: boolean
  immutable?: boolean
  options?: string[]
}

export function isSecret(field: ConfigField) {
  return field.type === 'secret' || field.type === 'password'
}

export function configInputValue(field: ConfigField, text: string, current?: ConfigValue) {
  const omit = isSecret(field) || (current === undefined && (field.type === 'integer' || field.type === 'path'))
  if (text === '' && omit) return undefined
  return text
}

function integerText(value: string) {
  const { sign, digits, exponent } = splitNumber(value)
  return sign + digits.padEnd(exponent + 1, '0')
}

// Only fields declared as integers in configuration use decimal text in the editor.
// Other response values keep the ordinary JSON types expected by the rest of the app.
export function decodeConfigResponse(text: string): unknown {
  const decoded = JSON.parse(text) as ConfigDocument | ConfigDocument[] | null
  if (decoded === null) return null
  const precise = parse(text) as ConfigDocument | ConfigDocument[]
  const documents = Array.isArray(decoded) ? decoded : [decoded]
  const sources = Array.isArray(precise) ? precise : [precise]
  for (const [index, document] of documents.entries()) {
    const source = sources[index]
    const fields = document.spec?.config ?? document.configFields ?? []
    const sourceFields = source.spec?.config ?? source.configFields ?? []
    for (const [position, field] of fields.entries()) {
      if (field.type !== 'integer') continue
      const exactDefault = sourceFields[position].default
      if (isLosslessNumber(exactDefault)) field.default = integerText(exactDefault.value)
      const exactValue = source.config?.[field.key]
      if (document.config && isLosslessNumber(exactValue)) {
        document.config[field.key] = integerText(exactValue.value)
      }
    }
  }
  return decoded
}

export function encodeConfigRequest(
  body: { config: Config; [key: string]: unknown },
  fields: ConfigField[],
): string {
  const config: Record<string, ConfigValue | bigint> = {}
  for (const field of fields) {
    const value = body.config[field.key]
    if (value === undefined) continue
    if (field.type !== 'integer') {
      config[field.key] = value
      continue
    }
    const error = `${field.label || field.key} requires a signed 64-bit integer.`
    if (typeof value !== 'string' || !/^-?[0-9]+$/.test(value)) throw new Error(error)
    const integer = BigInt(value)
    if (BigInt.asIntN(64, integer) !== integer) throw new Error(error)
    config[field.key] = integer
  }
  return stringify({ ...body, config })!
}

export function configTextForTextarea(value: string) {
  return value.replace(/\r\n?/g, '\n')
}

function configTextOffset(raw: string, offset: number) {
  // The textarea counts UTF-16 units and displays CRLF as a single newline.
  let index = 0
  for (let position = 0; position < offset; position++, index++) {
    if (raw[index] === '\r' && raw[index + 1] === '\n') index++
  }
  return index
}

export function replaceConfigText(raw: string, start: number, end: number, inserted: string) {
  const prefix = raw.slice(0, configTextOffset(raw, start))
  const suffix = raw.slice(configTextOffset(raw, end))
  // Separate adjacent newline characters that would otherwise merge into one CRLF.
  const before = prefix.endsWith('\r') && (inserted || suffix).startsWith('\n') ? '\r' : ''
  const after = inserted.endsWith('\r') && suffix.startsWith('\n') ? '\n' : ''
  return prefix + before + inserted + after + suffix
}

interface ConfigTextEvent {
  inputType: string
  caret: number
}

interface ConfigTextSelection {
  start: number
  end: number
}

type ConfigTextEdit = ConfigTextEvent & ConfigTextSelection

function textChange(previous: string, edited: string) {
  let start = 0
  while (start < previous.length && start < edited.length && previous[start] === edited[start]) start++
  let end = previous.length
  let editedEnd = edited.length
  while (end > start && editedEnd > start && previous[end - 1] === edited[editedEnd - 1]) {
    end--
    editedEnd--
  }
  return { start, removed: previous.slice(start, end), inserted: edited.slice(start, editedEnd) }
}

export function applyConfigTextEdit(raw: string, edited: string, edit?: ConfigTextEdit) {
  const previous = configTextForTextarea(raw)
  if (previous === raw) return edited

  if (edit && (edit.inputType.startsWith('delete') || edit.inputType.startsWith('insert'))) {
    let { start, end } = edit
    if (edit.inputType.startsWith('delete') && start === end) {
      // The browser places the caret at the start of a collapsed deletion.
      start = edit.caret
      end = start + previous.length - edited.length
    }
    const insertedEnd = edited.length - (previous.length - end)
    if (start >= 0 && start <= end && end <= previous.length && insertedEnd >= start &&
      insertedEnd === edit.caret && previous.slice(0, start) === edited.slice(0, start) &&
      previous.slice(end) === edited.slice(insertedEnd)) {
      return replaceConfigText(raw, start, end, edited.slice(start, insertedEnd))
    }
  }

  // Some browser actions have no matching pre-edit selection.
  const { start, removed, inserted } = textChange(previous, edited)
  return replaceConfigText(raw, start, start + removed.length, inserted)
}

type HistoryChange = ReturnType<typeof textChange> & { selection?: ConfigTextEdit }

export class ConfigTextHistory {
  private value?: string
  private changes: HistoryChange[] = []
  private cursor = 0

  private reset(value: string) {
    this.value = value
    this.changes = []
    this.cursor = 0
  }

  update(raw: string, edited: string, event: ConfigTextEvent, selection?: ConfigTextSelection, pasted?: string) {
    if (raw !== this.value) this.reset(raw)
    if (this.changes.length === 0 && !raw.includes('\r') && !pasted?.includes('\r')) return edited
    if (event.inputType === 'historyUndo' || event.inputType === 'historyRedo') {
      const restored = this.restore(raw, edited, event)
      if (restored !== undefined) return restored
      const value = applyConfigTextEdit(raw, edited)
      this.reset(value)
      return value
    }

    const edit = selection && { ...event, start: selection.start, end: selection.end }
    // The browser keeps native paste and undo behavior and reports a normalized textarea value.
    const exactPaste = selection && pasted !== undefined
      ? replaceConfigText(raw, selection.start, selection.end, pasted)
      : undefined
    const value = exactPaste !== undefined && configTextForTextarea(exactPaste) === edited
      ? exactPaste : applyConfigTextEdit(raw, edited, edit)
    if (value !== raw) {
      this.changes.length = this.cursor
      this.changes.push({ ...textChange(raw, value), selection: edit })
      this.cursor++
      this.value = value
    }
    return value
  }

  private restore(raw: string, edited: string, event: ConfigTextEvent) {
    const undo = event.inputType === 'historyUndo'
    const direction = undo ? -1 : 1
    let value = raw
    const matches = []
    for (let cursor = this.cursor + direction; cursor >= 0 && cursor <= this.changes.length; cursor += direction) {
      const { start, removed, inserted, selection } = this.changes[undo ? cursor : cursor - 1]
      const replace = undo ? inserted : removed
      value = value.slice(0, start) + (undo ? removed : inserted) + value.slice(start + replace.length)
      if (value === edited || configTextForTextarea(value) === edited) {
        matches.push({ cursor, value, atCaret: event.caret === (undo ? selection?.start : selection?.caret) })
      }
    }
    // Browsers can undo a group at once. Match their resulting text and use
    // the caret when several exact values have the same visible line breaks.
    const atCaret = matches.filter((match) => match.atCaret)
    const candidates = atCaret.length ? atCaret : matches
    let [match] = candidates
    if (!match) return undefined
    if (candidates.some((candidate) => candidate.value !== match.value)) {
      // An ambiguous history entry can still agree with the edit that
      // preserves the line endings outside the changed range.
      const preserved = applyConfigTextEdit(raw, edited)
      const agreeing = candidates.find((candidate) => candidate.value === preserved)
      if (!agreeing) return undefined
      match = agreeing
    }
    this.value = match.value
    this.cursor = match.cursor
    return match.value
  }
}
