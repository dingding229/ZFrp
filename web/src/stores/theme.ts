import { computed, ref, watchEffect } from 'vue'
import { defineStore } from 'pinia'
import { darkTheme, type GlobalThemeOverrides } from 'naive-ui'

export type ThemePreference = 'light' | 'dark' | 'system'

const STORAGE_KEY = 'zfrp:theme'

function readStoredPreference(): ThemePreference {
  try {
    const val = localStorage.getItem(STORAGE_KEY)
    if (val === 'light' || val === 'dark' || val === 'system') return val
  } catch {
    // ignore storage errors
  }
  return 'system'
}

export const useThemeStore = defineStore('theme', () => {
  const preference = ref<ThemePreference>(readStoredPreference())
  const systemDark = ref(
    typeof window !== 'undefined' && window.matchMedia('(prefers-color-scheme: dark)').matches,
  )

  if (typeof window !== 'undefined') {
    const mq = window.matchMedia('(prefers-color-scheme: dark)')
    mq.addEventListener('change', (event) => {
      systemDark.value = event.matches
    })
  }

  const resolved = computed<'light' | 'dark'>(() => {
    if (preference.value === 'system') return systemDark.value ? 'dark' : 'light'
    return preference.value
  })

  const isDark = computed(() => resolved.value === 'dark')
  const naiveTheme = computed(() => (isDark.value ? darkTheme : null))

  const themeOverrides = computed<GlobalThemeOverrides>(() => {
    const dark = isDark.value
    return {
      common: {
        primaryColor: dark ? '#3b82f6' : '#2563eb',
        primaryColorHover: dark ? '#60a5fa' : '#1d4ed8',
        primaryColorPressed: dark ? '#2563eb' : '#1e40af',
        primaryColorSuppl: dark ? '#3b82f6' : '#2563eb',
        infoColor: dark ? '#38bdf8' : '#0284c7',
        successColor: dark ? '#22c55e' : '#16a34a',
        warningColor: dark ? '#f59e0b' : '#d97706',
        errorColor: dark ? '#ef4444' : '#dc2626',
        bodyColor: dark ? '#0b1120' : '#f8fafc',
        cardColor: dark ? '#111827' : '#ffffff',
        modalColor: dark ? '#111827' : '#ffffff',
        popoverColor: dark ? '#1e293b' : '#ffffff',
        tableColor: dark ? '#111827' : '#ffffff',
        inputColor: dark ? '#0f172a' : '#ffffff',
        borderColor: dark ? '#1f2937' : '#e2e8f0',
        dividerColor: dark ? '#1f2937' : '#e2e8f0',
        borderRadius: '6px',
        borderRadiusSmall: '4px',
        fontFamily:
          "-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'PingFang SC', 'Microsoft YaHei', 'Helvetica Neue', Arial, sans-serif",
        fontFamilyMono:
          "'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, 'Liberation Mono', monospace",
      },
      Layout: {
        color: dark ? '#0b1120' : '#f8fafc',
        headerColor: dark ? '#111827' : '#ffffff',
        siderColor: dark ? '#111827' : '#ffffff',
        headerBorderColor: dark ? '#1f2937' : '#e2e8f0',
        siderBorderColor: dark ? '#1f2937' : '#e2e8f0',
      },
      Card: {
        color: dark ? '#111827' : '#ffffff',
        borderColor: dark ? '#1f2937' : '#e2e8f0',
        paddingMedium: '16px 20px',
      },
      DataTable: {
        thColor: dark ? '#0f172a' : '#f1f5f9',
        thTextColor: dark ? '#cbd5e1' : '#334155',
        tdColorHover: dark ? '#1e293b' : '#f8fafc',
        borderColor: dark ? '#1f2937' : '#e2e8f0',
      },
    }
  })

  function setPreference(next: ThemePreference) {
    preference.value = next
    try {
      localStorage.setItem(STORAGE_KEY, next)
    } catch {
      // ignore storage errors
    }
  }

  function toggle() {
    setPreference(isDark.value ? 'light' : 'dark')
  }

  watchEffect(() => {
    if (typeof document === 'undefined') return
    document.documentElement.dataset.theme = resolved.value
    document.documentElement.style.colorScheme = resolved.value
  })

  return {
    preference,
    resolved,
    isDark,
    naiveTheme,
    themeOverrides,
    setPreference,
    toggle,
  }
})
