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

For commercial licensing, please contact support@quantumnous.com
*/
// Copyright (c) QuantumNous and contributors.
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'

import {
  createPilotBudget,
  formatSupplierMicros,
  isDisabledBailian,
  pilotBudget,
} from './api'

export function PilotBudgetButton(props: {
  channel: { id: number; name: string }
  userID: number | undefined
  busy: boolean
}) {
  const { t } = useTranslation()
  const { id, name } = props.channel
  const [open, setOpen] = useState(false)
  const [confirmed, setConfirmed] = useState(false)
  const client = useQueryClient()
  const eligible = useQuery({
    queryKey: ['cost-management', props.userID, 'disabled-bailian', id, name],
    queryFn: ({ signal }) => isDisabledBailian(id, name, signal),
    retry: false,
    gcTime: 0,
  })
  const save = useMutation({
    mutationFn: () => createPilotBudget(id),
    retry: false,
    networkMode: 'always',
    onError: () => {
      toast.error(
        t(
          'Budget save not confirmed. Check the channel and refresh before trying again.'
        )
      )
    },
    onSettled: async () => {
      setOpen(false)
      setConfirmed(false)
      // A timeout can still mean the policy was committed. Read back, never replay.
      await client.invalidateQueries({
        queryKey: ['cost-management', props.userID, 'budget', id],
      })
    },
  })
  if (!eligible.isSuccess || !eligible.data) return null
  const blocked = props.busy || eligible.isFetching || save.isPending
  return (
    <>
      <Button disabled={blocked} onClick={() => setOpen(true)}>
        {t('Configure budget')}
      </Button>
      <ConfirmDialog
        open={open}
        onOpenChange={(value) => {
          if (save.isPending) return
          setOpen(value)
          setConfirmed(false)
        }}
        title={t('Configure budget')}
        desc={
          <div className='space-y-3'>
            <p className='text-foreground font-medium wrap-anywhere'>
              #{id} · {name}
            </p>
            <p>
              {t(
                'Bailian · {{model}} · One attempt in 30 minutes. Total and per-attempt limit: {{amount}}.',
                {
                  model: pilotBudget.model,
                  amount: formatSupplierMicros(
                    pilotBudget.attempt_ceiling_micros,
                    'USD'
                  ),
                }
              )}
            </p>
            <p>
              {t(
                'Request: up to {{bytes}} bytes. Output: up to {{tokens}} tokens. No streaming or thinking.',
                {
                  bytes: pilotBudget.max_request_bytes,
                  tokens: pilotBudget.max_output_tokens,
                }
              )}
            </p>
            <p>
              {t(
                'Budget protection is permanent, even after expiry. Saving does not enable the channel or send a request.'
              )}
            </p>
          </div>
        }
        isLoading={save.isPending}
        disabled={!confirmed || blocked}
        confirmText={t('Save changes')}
        handleConfirm={() => {
          if (!confirmed || blocked) return
          setConfirmed(false)
          save.mutate()
        }}
      >
        <div className='flex items-start gap-2'>
          <Checkbox
            id='confirm-pilot-budget'
            checked={confirmed}
            onCheckedChange={setConfirmed}
            disabled={save.isPending}
          />
          <Label
            htmlFor='confirm-pilot-budget'
            className='text-sm leading-5 font-normal'
          >
            {t(
              'I verified the ceiling at CNY 10/30 per million input/output tokens for a 64/16 token plan. The channel is manually disabled with no pending requests.'
            )}
          </Label>
        </div>
      </ConfirmDialog>
    </>
  )
}
