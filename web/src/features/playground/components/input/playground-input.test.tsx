import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, test, vi } from 'vitest'

import { DEFAULT_CONFIG, DEFAULT_PARAMETER_ENABLED } from '../../constants'
import { usePlaygroundConversation } from '../../hooks/use-playground-conversation'
import { PlaygroundInput } from './playground-input'

test('retains the exact rejected submission and clears only after it is accepted', async () => {
  const sendChat = vi.fn()
  const updateMessages = vi.fn()
  const user = userEvent.setup()
  const draft = '  keep this draft  '

  function Fixture({
    maxTokens,
    restricted,
  }: {
    maxTokens: number
    restricted: boolean
  }) {
    const config = {
      ...DEFAULT_CONFIG,
      max_tokens: maxTokens,
      restrictedTextMode: restricted,
    }
    const { handleSendMessage } = usePlaygroundConversation({
      config,
      messages: [],
      sendChat,
      updateMessages,
    })
    return (
      <PlaygroundInput
        config={config}
        onSubmit={handleSendMessage}
        models={[]}
        groups={[]}
        modelValue=''
        groupValue=''
        onModelChange={() => undefined}
        onGroupChange={() => undefined}
        onConfigChange={() => undefined}
        onParameterEnabledChange={() => undefined}
        parameterEnabled={DEFAULT_PARAMETER_ENABLED}
      />
    )
  }

  const { rerender } = render(<Fixture maxTokens={0} restricted />)
  const textarea = screen.getByRole('textbox')
  await user.type(textarea, draft + '{Enter}')
  expect(sendChat).not.toHaveBeenCalled()
  expect(updateMessages).not.toHaveBeenCalled()
  expect(textarea).toHaveValue(draft)

  rerender(<Fixture maxTokens={16} restricted />)
  await user.type(textarea, '{Enter}')
  await waitFor(() => expect(sendChat).toHaveBeenCalledTimes(1))
  expect(textarea).toHaveValue('')

  rerender(<Fixture maxTokens={0} restricted={false} />)
  await user.type(textarea, 'ordinary mode{Enter}')
  await waitFor(() => expect(sendChat).toHaveBeenCalledTimes(2))
  expect(textarea).toHaveValue('')
})
