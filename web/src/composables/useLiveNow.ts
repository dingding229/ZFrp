import { onUnmounted, ref, watch } from 'vue'

/**
 * 按需周期更新当前时间戳；当回调返回 null 时暂停计时器，组件卸载时自动清理。
 */
export function useLiveNow(intervalGetter: () => number | null) {
  const nowTick = ref(Date.now())
  let timer: ReturnType<typeof setInterval> | null = null

  function clearTimer() {
    if (timer !== null) {
      clearInterval(timer)
      timer = null
    }
  }

  watch(
    intervalGetter,
    (ms) => {
      clearTimer()
      if (ms !== null && ms > 0) {
        nowTick.value = Date.now()
        timer = setInterval(() => {
          nowTick.value = Date.now()
        }, ms)
      }
    },
    { immediate: true },
  )

  onUnmounted(clearTimer)

  return nowTick
}
