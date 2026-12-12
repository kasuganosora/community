import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { userApi } from '@/domains/user/infrastructure/userApi'
import { MessagePlugin } from '@/shared/ui/feedback'
import EmailChangeForm from '../EmailChangeForm.vue'

vi.mock('@/shared/ui/feedback', () => ({ MessagePlugin: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } }))

afterEach(() => { document.body.innerHTML = ''; vi.clearAllMocks() })

function mountForm() {
  setActivePinia(createPinia())
  return mount(EmailChangeForm, { attachTo: document.body })
}

async function fill(w: ReturnType<typeof mountForm>, email: string, confirm: string, password = 'current-password') {
  await w.get('#set-email-password').setValue(password)
  await w.get('#set-email-new').setValue(email)
  await w.get('#set-email-confirm').setValue(confirm)
}

describe('EmailChangeForm', () => {
  it('shows the change form on the account security section', () => {
    const w = mountForm()
    expect(w.get('button[type=submit]').text()).toContain('修改邮箱')
    expect(w.text()).toContain('新邮箱')
    expect(w.text()).toContain('确认新邮箱')
    expect(w.text()).toContain('当前邮箱保持不变')
    w.unmount()
  })

  it('rejects a mismatched confirmation without calling the server', async () => {
    const send = vi.spyOn(userApi, 'requestEmailChange')
    const w = mountForm()
    await fill(w, 'next@example.test', 'other@example.test')
    await w.get('form').trigger('submit')
    expect(w.get('[role=alert]').text()).toContain('不一致')
    expect(send).not.toHaveBeenCalled()
    w.unmount()
  })

  it('mails the new address only after the current password is sent', async () => {
    let resolve!: () => void
    const pending = new Promise<void>(done => { resolve = done })
    const send = vi.spyOn(userApi, 'requestEmailChange').mockReturnValue(pending)
    const w = mountForm()
    await fill(w, ' next@example.test ', 'next@example.test')
    const first = w.get('form').trigger('submit')
    await flushPromises()
    await w.get('form').trigger('submit')
    expect(send).toHaveBeenCalledTimes(1)
    expect(send).toHaveBeenCalledWith('current-password', 'next@example.test', 'next@example.test', '')
    resolve()
    await first
    await flushPromises()
    expect(MessagePlugin.success).toHaveBeenCalled()
    w.unmount()
  })

  it('asks for a second factor when the server requires the same proof as a password change', async () => {
    const send = vi.spyOn(userApi, 'requestEmailChange')
      .mockRejectedValueOnce(Object.assign(new Error('需要两步验证码'), { apiMessage: 'two_factor_required' }))
      .mockResolvedValueOnce(undefined)
    const w = mountForm()
    await fill(w, 'next@example.test', 'next@example.test')
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(w.find('#set-email-otp').exists()).toBe(true)
    await w.get('#set-email-new').setValue('next@example.test')
    await w.get('#set-email-confirm').setValue('next@example.test')
    await w.get('#set-email-password').setValue('current-password')
    await w.get('#set-email-otp').setValue('123456')
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(send).toHaveBeenLastCalledWith('current-password', 'next@example.test', 'next@example.test', '123456')
    w.unmount()
  })
})
