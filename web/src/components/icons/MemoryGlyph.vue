<script setup lang="ts">
// 图形放在 assets/icons/memory/*.svg，这里只用 mask 着色（随 currentColor），不内联 SVG。
type Kind = 'back' | 'book' | 'constellation' | 'fit' | 'layers' | 'link' | 'list' | 'map' | 'minus' | 'more' | 'plus' | 'search'
const props = withDefaults(defineProps<{ kind: Kind; size?: number }>(), { size: 16 })
</script>
<template>
  <span class="memory-glyph" :class="'k-' + props.kind" aria-hidden="true" :style="{ width: props.size + 'px', height: props.size + 'px' }"></span>
</template>
<style scoped>
.memory-glyph{display:inline-block;flex-shrink:0;background:currentColor;-webkit-mask:var(--glyph) center/contain no-repeat;mask:var(--glyph) center/contain no-repeat}
.k-back{--glyph:url('../../assets/icons/memory/back.svg')}
.k-book{--glyph:url('../../assets/icons/memory/book.svg')}
.k-constellation{--glyph:url('../../assets/icons/memory/constellation.svg')}
.k-fit{--glyph:url('../../assets/icons/memory/fit.svg')}
.k-layers{--glyph:url('../../assets/icons/memory/layers.svg')}
.k-link{--glyph:url('../../assets/icons/memory/link.svg')}
.k-list{--glyph:url('../../assets/icons/memory/list.svg')}
.k-map{--glyph:url('../../assets/icons/memory/map.svg')}
.k-minus{--glyph:url('../../assets/icons/memory/minus.svg')}
.k-more{--glyph:url('../../assets/icons/memory/more.svg')}
.k-plus{--glyph:url('../../assets/icons/memory/plus.svg')}
.k-search{--glyph:url('../../assets/icons/memory/search.svg')}
</style>
