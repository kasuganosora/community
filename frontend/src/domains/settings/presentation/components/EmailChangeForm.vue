<script setup lang="ts">
import { ref, reactive } from 'vue'
import { useSettingsScope } from '../composables/useSettingsScope'
import { MessagePlugin } from '@/shared/ui/feedback'
import { useAuthStore } from '@/domains/auth/presentation/stores/authStore'
import { userApi } from '@/domains/user/infrastructure/userApi'
import { validateEmailChange } from '../../domain/validation'

import { t } from '@/shared/i18n'
const authStore = useAuthStore()
const form = reactive({ password: '', email: '', confirm: '', otp: '' })
const needOtp = ref(false)
const error = ref<string | null>(null)
const saving = ref(false)
const scope = useSettingsScope(() => { form.password = form.email = form.confirm = form.otp = ''; needOtp.value = false; error.value = null; saving.value = false })

async function submit() {
  if (saving.value) return
  const current = scope()
  error.value = validateEmailChange(form.password, form.email, form.confirm)
  if (error.value) return
  saving.value = true
  try {
    await userApi.requestEmailChange(form.password, form.email.trim(), form.confirm.trim(), form.otp.trim())
    if (!current()) return
    form.password = form.email = form.confirm = form.otp = ''
    needOtp.value = false
    MessagePlugin.success(t('settings.EmailChange.sent'))
  } catch (e) {
    if (!current()) return
    const api = (e as { apiMessage?: string })?.apiMessage
    if (api === 'two_factor_required') { needOtp.value = true; error.value = t('settings.TwoFactor.codeRequired'); return }
    if (api === 'invalid_two_factor_code') { form.otp = ''; error.value = t('settings.TwoFactor.wrongCode'); return }
    if (api === 'two_factor_locked') { error.value = t('settings.TwoFactor.locked'); return }
    const msg = e instanceof Error ? e.message : t('settings.EmailChange.failed')
    error.value = msg === 'old password is wrong' ? t('settings.PasswordSettingsForm.s9') : msg
  } finally {
    if (current()) saving.value = false
  }
}
</script>

<template>
  <form class="settings-form" data-testid="email-change-form" @submit.prevent="submit">
    <input type="text" class="sr-only" autocomplete="username" :value="authStore.currentUser?.username" tabindex="-1" aria-hidden="true" readonly />
    <p class="settings-field__hint">{{ $t('settings.EmailChange.hint') }}</p>
    <div class="settings-field">
      <label for="set-email-password" class="settings-field__label">{{ $t('settings.EmailChange.password') }}</label>
      <input id="set-email-password" v-model="form.password" class="settings-input" type="password" autocomplete="current-password" />
    </div>
    <div class="settings-field">
      <label for="set-email-new" class="settings-field__label">{{ $t('settings.EmailChange.email') }}</label>
      <input id="set-email-new" v-model="form.email" class="settings-input" type="email" autocomplete="email" inputmode="email" spellcheck="false" />
    </div>
    <div class="settings-field">
      <label for="set-email-confirm" class="settings-field__label">{{ $t('settings.EmailChange.confirm') }}</label>
      <input id="set-email-confirm" v-model="form.confirm" class="settings-input" type="email" autocomplete="email" inputmode="email" spellcheck="false" />
    </div>
    <div v-if="needOtp" class="settings-field">
      <label for="set-email-otp" class="settings-field__label">{{ $t('settings.TwoFactor.codeOrBackup') }}</label>
      <input id="set-email-otp" v-model="form.otp" class="settings-input" autocomplete="one-time-code" autocapitalize="off" spellcheck="false" maxlength="32" />
    </div>
    <p v-if="error" class="settings-error" role="alert">{{ error }}</p>
    <div class="settings-actions">
      <button type="submit" class="btn btn--primary btn--sm" :disabled="saving">
        {{ saving ? $t('settings.EmailChange.submitting') : $t('settings.EmailChange.submit') }}
      </button>
    </div>
  </form>
</template>
