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
        primaryColor: dark ? '#60a5fa' : '#2563eb',
        primaryColorHover: dark ? '#93c5fd' : '#1d4ed8',
        primaryColorPressed: dark ? '#3b82f6' : '#1e40af',
        primaryColorSuppl: dark ? '#60a5fa' : '#2563eb',
        infoColor: dark ? '#38bdf8' : '#0369a1',
        successColor: dark ? '#4ade80' : '#15803d',
        warningColor: dark ? '#fbbf24' : '#b45309',
        errorColor: dark ? '#f87171' : '#dc2626',
        bodyColor: dark ? '#0b1120' : '#f8fafc',
        cardColor: dark ? '#111827' : '#ffffff',
        modalColor: dark ? '#111827' : '#ffffff',
        popoverColor: dark ? '#1e293b' : '#ffffff',
        tableColor: dark ? '#111827' : '#ffffff',
        inputColor: dark ? '#0f172a' : '#ffffff',
        borderColor: dark ? '#1f2937' : '#e2e8f0',
        dividerColor: dark ? '#1f2937' : '#e2e8f0',
        textColor3: dark ? '#94a3b8' : '#575d66',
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
      Menu: {
        groupTextColor: dark ? '#94a3b8' : '#475569',
      },
      Tabs: {
        tabTextColorActiveLine: dark ? '#60a5fa' : '#2563eb',
        tabTextColorHoverLine: dark ? '#93c5fd' : '#1d4ed8',
        barColor: dark ? '#60a5fa' : '#2563eb',
      },
      Steps: {
        headerTextColorWait: dark ? '#94a3b8' : '#475569',
        descriptionTextColorWait: dark ? '#94a3b8' : '#475569',
        indicatorTextColorWait: dark ? '#94a3b8' : '#475569',
        indicatorBorderColorWait: dark ? '#64748b' : '#64748b',
        splitorColorWait: dark ? '#334155' : '#cbd5e1',
      },
      Tag: {
        textColorPrimary: dark ? '#93c5fd' : '#1e40af',
        textColorInfo: dark ? '#7dd3fc' : '#075985',
        textColorSuccess: dark ? '#4ade80' : '#14532d',
        textColorWarning: dark ? '#fcd34d' : '#92400e',
        textColorError: dark ? '#fca5a5' : '#991b1b',
      },
      Empty: {
        textColor: dark ? '#94a3b8' : '#575d66',
      },
      Button: {
        colorPrimary: '#2563eb',
        colorHoverPrimary: '#1d4ed8',
        colorPressedPrimary: '#1e40af',
        colorFocusPrimary: '#1d4ed8',
        textColorPrimary: '#ffffff',
        textColorHoverPrimary: '#ffffff',
        textColorPressedPrimary: '#ffffff',
        textColorFocusPrimary: '#ffffff',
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
