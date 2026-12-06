/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.
*/
import { describe, expect, test } from 'vitest'

import { DEFAULT_CONFIG } from '../../../constants'
import type { Message, ParameterEnabled } from '../../../types'
import { buildChatCompletionPayload } from '../payload-builder'

const messages: Message[] = [
  {
    key: 'message-1',
    from: 'user',
    versions: [{ id: 'version-1', content: 'hello' }],
  },
]

const allParametersEnabled: ParameterEnabled = {
  temperature: true,
  top_p: true,
  max_tokens: true,
  frequency_penalty: true,
  presence_penalty: true,
  seed: true,
}

describe('buildChatCompletionPayload', () => {
  test('sends only max_tokens in restricted text mode', () => {
    const payload = buildChatCompletionPayload(
      messages,
      {
        ...DEFAULT_CONFIG,
        model: 'managed-model',
        max_tokens: 256,
        seed: 7,
        restrictedTextMode: true,
      },
      allParametersEnabled
    )

    expect(payload).toEqual({
      model: 'managed-model',
      group: 'default',
      messages: [{ role: 'user', content: 'hello' }],
      stream: true,
      max_tokens: 256,
    })
  })

  test('preserves ordinary parameter behavior outside restricted mode', () => {
    const payload = buildChatCompletionPayload(
      messages,
      {
        ...DEFAULT_CONFIG,
        model: 'ordinary-model',
        max_tokens: 256,
        seed: 7,
        restrictedTextMode: false,
      },
      allParametersEnabled
    )

    expect(payload).toMatchObject({
      temperature: 0.7,
      top_p: 1,
      max_tokens: 256,
      frequency_penalty: 0,
      presence_penalty: 0,
      seed: 7,
    })
  })

  test('does not send an invalid output limit in restricted mode', () => {
    const payload = buildChatCompletionPayload(
      messages,
      {
        ...DEFAULT_CONFIG,
        max_tokens: 0,
        restrictedTextMode: true,
      },
      allParametersEnabled
    )

    expect(payload).not.toHaveProperty('max_tokens')
  })
})
