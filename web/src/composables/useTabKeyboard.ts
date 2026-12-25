import { nextTick, type HTMLAttributes, type MaybeRefOrGetter, toValue, type Ref } from 'vue'

/**
 * 为 Naive UI NTabPane 的 tab-props 提供无障碍角色、roving tabindex 及键盘导航（左右箭头/Home/End/Enter/Space）。
 */
export function useTabKeyboard(
  tabNames: MaybeRefOrGetter<readonly string[]>,
  activeTab: Ref<string>,
) {
  function focusTab(name: string) {
    void nextTick(() => {
      const target = document.querySelector<HTMLElement>(
        `.n-tabs-tab[role="tab"][data-tab-name="${CSS.escape(name)}"]`,
      )
      target?.focus()
    })
  }

  function activateTab(name: string) {
    activeTab.value = name
    focusTab(name)
  }

  function getTabProps(name: string): HTMLAttributes & Record<string, unknown> {
    const selected = activeTab.value === name
    return {
      role: 'tab',
      tabindex: selected ? 0 : -1,
      'aria-selected': selected,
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

  return { getTabProps, activateTab }
}
