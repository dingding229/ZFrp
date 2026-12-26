import assert from 'node:assert/strict'
import test from 'node:test'
import { nextTick, ref } from 'vue'
import { useTabKeyboard } from './useTabKeyboard.ts'

test('useTabKeyboard 输出 WAI-ARIA 属性并支持方向键、Home/End 与 onActivate 回调', async () => {
  const active = ref('instance')
  const activated = []

  const { getTabProps, getTabId, getPanelId } = useTabKeyboard(
    ['instance', 'events', 'audit'],
    active,
    {
      idPrefix: 'logs-tab',
      label: '日志分类',
      onActivate: (name) => {
        activated.push(name)
        active.value = name
      },
    },
  )

  const initialProps = getTabProps('instance')
  const secondProps = getTabProps('events')
  assert.equal(initialProps.role, 'tab')
  assert.equal(initialProps.tabindex, 0)
  assert.equal(initialProps['aria-selected'], true)
  assert.equal(initialProps['aria-controls'], getPanelId('instance'))
  assert.equal(initialProps.id, getTabId('instance'))

  assert.equal(secondProps.role, 'tab')
  assert.equal(secondProps.tabindex, -1)
  assert.equal(secondProps['aria-selected'], false)

  let prevented = false
  const makeEvent = (key) => {
    prevented = false
    return {
      key,
      preventDefault() {
        prevented = true
      },
    }
  }

  ;(initialProps.onKeydown)(makeEvent('ArrowRight'))
  assert.equal(prevented, true)
  assert.equal(active.value, 'events')
  assert.equal(getTabProps('events').tabindex, 0)
  assert.equal(getTabProps('events')['aria-selected'], true)
  assert.equal(getTabProps('instance').tabindex, -1)

  ;(getTabProps('events').onKeydown)(makeEvent('End'))
  assert.equal(active.value, 'audit')

  ;(getTabProps('audit').onKeydown)(makeEvent('ArrowRight'))
  assert.equal(active.value, 'instance')

  ;(getTabProps('instance').onKeydown)(makeEvent('ArrowLeft'))
  assert.equal(active.value, 'audit')

  ;(getTabProps('audit').onKeydown)(makeEvent('Home'))
  assert.equal(active.value, 'instance')

  assert.deepEqual(activated, ['events', 'audit', 'instance', 'audit', 'instance'])
  await nextTick()
})
