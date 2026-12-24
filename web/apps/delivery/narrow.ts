import { ref } from 'vue'
/** 手机宽度：整页滚动，中间块一次看一个对话。 */
const q = typeof matchMedia === 'function' ? matchMedia('(max-width: 680px)') : undefined
export const narrow = ref(!!q?.matches)
q?.addEventListener('change', (e) => { narrow.value = e.matches })
