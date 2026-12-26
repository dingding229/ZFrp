import {
  getCurrentInstance,
  nextTick,
  onMounted,
  toValue,
  watch,
  type HTMLAttributes,
  type MaybeRefOrGetter,
  type Ref,
} from 'vue'

export interface UseTabKeyboardOptions {
  /** 用于避免同一页面多组标签页的 ID 冲突，默认为 tab。 */
  idPrefix?: string
  /** 为 tablist 设置无障碍名称。 */
  label?: string
  /** 键盘激活新页签时的回调（未传则直接写入 activeTab.value）。 */
  onActivate?: (name: string) => void
}

/**
 * 为 Naive UI NTabs / NTabPane 提供完整的 WAI-ARIA 角色关联（tablist / tab / tabpanel）
 * 与 roving tabindex 键盘导航（左右箭头 / Home / End / Enter / Space）。
 */
export function useTabKeyboard(
  tabNames: MaybeRefOrGetter<readonly string[]>,
  activeTab: Ref<string>,
  options?: UseTabKeyboardOptions,
) {
  const prefix = options?.idPrefix ?? 'tab'

  function getTabId(name: string): string {
    return `${prefix}-${name}`
  }

  function getPanelId(name: string): string {
    return `${prefix}-panel-${name}`
  }

  function syncAriaAttributes() {
    if (typeof document === 'undefined') return
    const names = toValue(tabNames)
    if (names.length === 0) return

    const firstTab = document.getElementById(getTabId(names[0]!))
    const tablist = firstTab?.closest('.n-tabs-wrapper') ?? firstTab?.parentElement
    if (tablist) {
      tablist.setAttribute('role', 'tablist')
      tablist.setAttribute('aria-orientation', 'horizontal')
      if (options?.label) {
        tablist.setAttribute('aria-label', options.label)
      }
    }

    const tabsRoot = firstTab?.closest('.n-tabs')
    if (!tabsRoot) return

    for (const name of names) {
      const panelEl =
        tabsRoot.querySelector<HTMLElement>(`.n-tab-pane[data-name="${CSS.escape(name)}"]`) ??
        tabsRoot.querySelector<HTMLElement>(`#${CSS.escape(getPanelId(name))}`)
      if (panelEl) {
        panelEl.setAttribute('id', getPanelId(name))
        panelEl.setAttribute('role', 'tabpanel')
        panelEl.setAttribute('aria-labelledby', getTabId(name))
      }
    }

    // Naive UI 默认不带 data-name 时，按当前已激活页签定位唯一显示的 .n-tab-pane
    const activePanel = tabsRoot.querySelector<HTMLElement>(
      '.n-tab-pane:not([style*="display: none"])',
    )
    if (activePanel && !activePanel.getAttribute('role')) {
      activePanel.setAttribute('id', getPanelId(activeTab.value))
      activePanel.setAttribute('role', 'tabpanel')
      activePanel.setAttribute('aria-labelledby', getTabId(activeTab.value))
    }
  }

  if (getCurrentInstance()) {
    onMounted(() => {
      void nextTick(syncAriaAttributes)
    })
  }

  watch(
    activeTab,
    () => {
      void nextTick(syncAriaAttributes)
    },
    { flush: 'post' },
  )

  function focusTab(name: string) {
    void nextTick(() => {
      if (typeof document === 'undefined') return
      const target =
        document.getElementById(getTabId(name)) ??
        document.querySelector<HTMLElement>(
          `.n-tabs-tab[role="tab"][data-tab-name="${CSS.escape(name)}"]`,
        )
      target?.focus()
    })
  }

  function activateTab(name: string) {
    if (options?.onActivate) {
      options.onActivate(name)
    } else {
      activeTab.value = name
    }
    focusTab(name)
  }

  function getTabProps(name: string): HTMLAttributes & Record<string, unknown> {
    const selected = activeTab.value === name
    return {
      id: getTabId(name),
      role: 'tab',
      tabindex: selected ? 0 : -1,
      'aria-selected': selected,
      'aria-controls': getPanelId(name),
      'data-tab-name': name,
      onKeydown: (event: KeyboardEvent) => {
        const names = toValue(tabNames)
        const idx = names.indexOf(name)
        if (idx === -1) return

        let nextName: string | undefined
        if (event.key === 'ArrowRight') {
          nextName = names[(idx + 1) % names.length]
        } else if (event.key === 'ArrowLeft') {
          nextName = names[(idx - 1 + names.length) % names.length]
        } else if (event.key === 'Home') {
          nextName = names[0]
        } else if (event.key === 'End') {
          nextName = names[names.length - 1]
        } else if (event.key === 'Enter' || event.key === ' ') {
          event.preventDefault()
          activateTab(name)
          return
        }

        if (nextName !== undefined) {
          event.preventDefault()
          activateTab(nextName)
        }
      },
    }
  }

  return { getTabProps, getTabId, getPanelId, activateTab, syncAriaAttributes }
}
