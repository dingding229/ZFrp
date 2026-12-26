<script setup lang="ts" generic="T extends object">
import {
  NCard,
  NCheckbox,
  NDataTable,
  NPagination,
  NSpin,
  type DataTableBaseColumn,
  type DataTableColumns,
} from 'naive-ui'
import {
  computed,
  defineComponent,
  nextTick,
  onBeforeUnmount,
  onMounted,
  ref,
  watch,
  type PropType,
  type VNodeChild,
} from 'vue'
import { useViewport } from '@/composables/useViewport'
import EmptyState from './EmptyState.vue'

export interface TablePagination {
  page: number
  pageSize: number
  total: number
  pageSizes?: number[]
}

const props = withDefaults(
  defineProps<{
    columns: DataTableColumns<T>
    data: T[]
    rowKey: (row: T) => string | number
    loading?: boolean
    checkedRowKeys?: Array<string | number>
    pagination?: TablePagination | false
    scrollX?: number
    emptyTitle?: string
    emptyDescription?: string
    ariaLabel?: string
  }>(),
  {
    loading: false,
    pagination: false,
    emptyTitle: '暂无数据',
  },
)

const emit = defineEmits<{
  'update:checkedRowKeys': [keys: Array<string | number>]
  'update:page': [page: number]
  'update:pageSize': [pageSize: number]
  rowClick: [row: T]
}>()

const { isMobile } = useViewport()
const rootRef = ref<HTMLElement | null>(null)
const desktopWrapRef = ref<HTMLElement | null>(null)
const effectiveScrollX = computed(() => (props.data.length > 0 ? props.scrollX : undefined))
const scrollRegionLabel = computed(() =>
  props.ariaLabel ? `${props.ariaLabel}（可横向滚动）` : '表格内容（可横向滚动）',
)

const managedOriginalTabindex = new WeakMap<HTMLElement, string | null>()
let resizeObserver: ResizeObserver | null = null
let mutationObserver: MutationObserver | null = null
let syncRafId: number | null = null
let applyingScrollAttrs = false

function isElementScrollable(el: HTMLElement): boolean {
  const style = window.getComputedStyle(el)
  const canScrollX =
    (style.overflowX === 'auto' || style.overflowX === 'scroll') &&
    el.clientWidth > 0 &&
    el.scrollWidth > el.clientWidth + 1
  const canScrollY =
    (style.overflowY === 'auto' || style.overflowY === 'scroll') &&
    el.clientHeight > 0 &&
    el.scrollHeight > el.clientHeight + 1
  return canScrollX || canScrollY
}

function collectScrollCandidates(root: HTMLElement): HTMLElement[] {
  const candidates: HTMLElement[] = [root]
  for (const node of root.querySelectorAll<HTMLElement>(
    '.n-scrollbar-container, .n-data-table-base-table-body, .n-data-table-base-table-header',
  )) {
    candidates.push(node)
  }
  return candidates
}

function syncSelectionAndPaginationA11y(container: HTMLElement) {
  for (const checkbox of container.querySelectorAll<HTMLElement>(
    '.n-data-table-th--selection .n-checkbox[role="checkbox"], .n-data-table-td--selection .n-checkbox[role="checkbox"]',
  )) {
    const labelledBy = checkbox.getAttribute('aria-labelledby')
    const labelText = labelledBy
      ? (document.getElementById(labelledBy)?.textContent?.trim() ?? '')
      : ''
    if (!checkbox.getAttribute('aria-label') && !labelText) {
      if (labelledBy) checkbox.removeAttribute('aria-labelledby')
      const isHeader = Boolean(checkbox.closest('.n-data-table-th--selection'))
      checkbox.setAttribute('aria-label', isHeader ? '全选本页' : '选择此行')
    }
  }

  for (const input of container.querySelectorAll<HTMLInputElement>(
    '.responsive-table-pagination input',
  )) {
    if (!input.getAttribute('aria-label') && !input.getAttribute('aria-labelledby')) {
      input.setAttribute('aria-label', '跳转到页码')
    }
  }
}

function syncScrollAccessibility() {
  const tableRoot = rootRef.value
  if (!tableRoot) return

  applyingScrollAttrs = true
  try {
    syncSelectionAndPaginationA11y(tableRoot)

    const root = desktopWrapRef.value
    if (!root || isMobile.value) return

    const label = scrollRegionLabel.value
    for (const el of collectScrollCandidates(root)) {
      if (isElementScrollable(el)) {
        if (!managedOriginalTabindex.has(el)) {
          managedOriginalTabindex.set(el, el.getAttribute('tabindex'))
        }
        if (el.getAttribute('tabindex') !== '0') el.setAttribute('tabindex', '0')
        if (el.getAttribute('role') !== 'region') el.setAttribute('role', 'region')
        if (el.getAttribute('aria-label') !== label) el.setAttribute('aria-label', label)
      } else if (managedOriginalTabindex.has(el)) {
        const orig = managedOriginalTabindex.get(el) ?? null
        if (orig === null) el.removeAttribute('tabindex')
        else el.setAttribute('tabindex', orig)
        el.removeAttribute('role')
        el.removeAttribute('aria-label')
        managedOriginalTabindex.delete(el)
      }
    }
  } finally {
    applyingScrollAttrs = false
  }
}

function observeScrollTargets() {
  if (!resizeObserver || !desktopWrapRef.value) return
  resizeObserver.disconnect()
  resizeObserver.observe(desktopWrapRef.value)
  for (const el of desktopWrapRef.value.querySelectorAll<HTMLElement>(
    '.n-scrollbar-container, .n-data-table-base-table-body table',
  )) {
    resizeObserver.observe(el)
  }
}

function scheduleSyncScrollAccessibility() {
  if (typeof window === 'undefined') return
  if (syncRafId !== null) {
    window.cancelAnimationFrame(syncRafId)
  }
  syncRafId = window.requestAnimationFrame(() => {
    syncRafId = null
    observeScrollTargets()
    syncScrollAccessibility()
  })
}

watch(
  () => [rootRef.value, desktopWrapRef.value, isMobile.value] as const,
  async ([tableRoot, wrap, mobile]) => {
    mutationObserver?.disconnect()
    resizeObserver?.disconnect()
    if (tableRoot) {
      await nextTick()
      if (wrap && !mobile) {
        observeScrollTargets()
      }
      mutationObserver?.observe(tableRoot, { childList: true, subtree: true })
      syncScrollAccessibility()
    }
  },
  { immediate: true },
)

onMounted(() => {
  if (typeof ResizeObserver !== 'undefined') {
    resizeObserver = new ResizeObserver(() => {
      scheduleSyncScrollAccessibility()
    })
  }
  if (typeof MutationObserver !== 'undefined') {
    mutationObserver = new MutationObserver(() => {
      if (applyingScrollAttrs) return
      scheduleSyncScrollAccessibility()
    })
  }
  if (rootRef.value) {
    void nextTick().then(() => {
      if (desktopWrapRef.value && !isMobile.value) {
        observeScrollTargets()
      }
      if (rootRef.value) {
        mutationObserver?.observe(rootRef.value, { childList: true, subtree: true })
      }
      syncScrollAccessibility()
    })
  }
})

watch(
  () => [
    props.data.length,
    props.columns,
    props.loading,
    props.scrollX,
    props.ariaLabel,
    props.pagination,
  ],
  () => {
    void nextTick().then(() => {
      scheduleSyncScrollAccessibility()
    })
  },
)

onBeforeUnmount(() => {
  if (typeof window !== 'undefined' && syncRafId !== null) {
    window.cancelAnimationFrame(syncRafId)
    syncRafId = null
  }
  resizeObserver?.disconnect()
  resizeObserver = null
  mutationObserver?.disconnect()
  mutationObserver = null
})

const hasSelection = computed(() => props.checkedRowKeys !== undefined)

const displayColumns = computed(() => {
  return props.columns.filter(
    (col): col is DataTableBaseColumn<T> & { key: string; title: string } =>
      !('children' in col) &&
      'key' in col &&
      typeof col.key === 'string' &&
      'title' in col &&
      typeof col.title === 'string',
  )
})

const RenderVNode = defineComponent({
  name: 'ResponsiveTableRenderCell',
  props: {
    render: {
      type: Function as PropType<() => VNodeChild>,
      required: true,
    },
  },
  setup(cellProps) {
    return () => cellProps.render()
  },
})

function shouldIgnoreRowClick(event: MouseEvent): boolean {
  const target = event.target
  if (!(target instanceof Element)) return false
  return Boolean(
    target.closest(
      'button, a, input, select, textarea, label, [role="button"], [role="checkbox"], [role="link"], .n-checkbox, .n-data-table-td--selection',
    ),
  )
}

function isRowChecked(row: T): boolean {
  if (!props.checkedRowKeys) return false
  return props.checkedRowKeys.includes(props.rowKey(row))
}

function toggleRow(row: T, checked: boolean) {
  if (!props.checkedRowKeys) return
  const key = props.rowKey(row)
  const set = new Set(props.checkedRowKeys)
  if (checked) set.add(key)
  else set.delete(key)
  emit('update:checkedRowKeys', [...set])
}

function handleMobileCheckAreaClick(event: MouseEvent, row: T) {
  const target = event.target
  if (target instanceof Element && target.closest('.n-checkbox')) {
    return
  }
  toggleRow(row, !isRowChecked(row))
}

function handleMobileCardClick(event: MouseEvent, row: T) {
  if (shouldIgnoreRowClick(event)) return
  emit('rowClick', row)
}

function rowProps(row: T) {
  return {
    onClick: (event: MouseEvent) => {
      if (shouldIgnoreRowClick(event)) return
      emit('rowClick', row)
    },
  }
}

function readCellText(row: T, key: string): string {
  const record = row as Record<string, unknown>
  const val = record[key]
  if (val === null || val === undefined || val === '') return '—'
  if (typeof val === 'boolean') return val ? '是' : '否'
  if (typeof val === 'object') return JSON.stringify(val)
  return String(val)
}
</script>

<template>
  <div ref="rootRef" class="responsive-table">
    <div v-if="$slots.toolbar" class="responsive-table-toolbar">
      <slot name="toolbar" />
    </div>

    <template v-if="!isMobile">
      <div
        ref="desktopWrapRef"
        class="desktop-table-wrap"
        :class="{ 'desktop-table-wrap--empty': data.length === 0 }"
      >
        <NDataTable
          :columns="columns"
          :data="data"
          :row-key="rowKey"
          :loading="loading"
          :checked-row-keys="checkedRowKeys"
          :scroll-x="effectiveScrollX"
          :row-props="rowProps"
          :bordered="true"
          :single-line="false"
          @update:checked-row-keys="(keys) => emit('update:checkedRowKeys', keys)"
        >
          <template #empty>
            <slot name="empty">
              <EmptyState :title="emptyTitle" :description="emptyDescription" compact />
            </slot>
          </template>
        </NDataTable>
      </div>
    </template>

    <template v-else>
      <NSpin :show="loading">
        <div v-if="data.length === 0" class="mobile-empty">
          <slot name="empty">
            <EmptyState :title="emptyTitle" :description="emptyDescription" compact />
          </slot>
        </div>
        <div v-else class="mobile-card-list">
          <NCard
            v-for="(item, index) in data"
            :key="rowKey(item)"
            size="small"
            class="mobile-card"
            @click="(ev: MouseEvent) => handleMobileCardClick(ev, item)"
          >
            <div class="mobile-card-inner">
              <div
                v-if="hasSelection"
                class="mobile-card-check"
                @click.stop="(ev: MouseEvent) => handleMobileCheckAreaClick(ev, item)"
              >
                <NCheckbox
                  :checked="isRowChecked(item)"
                  aria-label="选择此项"
                  @update:checked="(checked) => toggleRow(item, checked)"
                />
              </div>
              <div class="mobile-card-content">
                <slot name="card" :item="item" :index="index">
                  <dl class="mobile-card-dl">
                    <div
                      v-for="col in displayColumns"
                      :key="col.key"
                      class="mobile-card-row"
                    >
                      <dt class="mobile-card-dt">{{ col.title }}</dt>
                      <dd class="mobile-card-dd">
                        <RenderVNode
                          v-if="col.render"
                          :render="() => col.render!(item, index)"
                        />
                        <template v-else>{{ readCellText(item, col.key) }}</template>
                      </dd>
                    </div>
                  </dl>
                </slot>
                <div v-if="$slots['card-actions']" class="mobile-card-actions" @click.stop>
                  <slot name="card-actions" :item="item" :index="index" />
                </div>
              </div>
            </div>
          </NCard>
        </div>
      </NSpin>
    </template>

    <div v-if="pagination && pagination.total > 0" class="responsive-table-pagination">
      <NPagination
        :page="pagination.page"
        :page-size="pagination.pageSize"
        :item-count="pagination.total"
        :page-sizes="pagination.pageSizes ?? [10, 20, 50, 100]"
        :show-size-picker="!isMobile"
        :simple="isMobile"
        @update:page="(p) => emit('update:page', p)"
        @update:page-size="(s) => emit('update:pageSize', s)"
      />
    </div>
  </div>
</template>

<style scoped>
.responsive-table {
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
}

.responsive-table-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.desktop-table-wrap {
  width: 100%;
  overflow-x: auto;
}

.desktop-table-wrap--empty :deep(table) {
  width: 100% !important;
  min-width: 0 !important;
}

.desktop-table-wrap--empty :deep(col) {
  width: auto !important;
  min-width: 0 !important;
}

.mobile-card-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.mobile-card {
  width: 100%;
}

.mobile-card-inner {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  min-width: 0;
}

.mobile-card-check {
  min-width: 44px;
  min-height: 44px;
  margin: -6px 0 -6px -8px;
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  cursor: pointer;
}

.mobile-card-content {
  flex: 1 1 auto;
  min-width: 0;
}

.mobile-card-dl {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.mobile-card-row {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  gap: 12px;
  font-size: 13px;
}

.mobile-card-dt {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.mobile-card-dd {
  margin: 0;
  text-align: right;
  overflow-wrap: anywhere;
}

.mobile-card-actions {
  margin-top: 10px;
  padding-top: 10px;
  border-top: 1px solid var(--zfrp-border);
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.responsive-table-pagination {
  display: flex;
  justify-content: flex-end;
  padding-top: 4px;
}

@media (max-width: 767px) {
  .responsive-table-pagination {
    justify-content: center;
  }
}
</style>
