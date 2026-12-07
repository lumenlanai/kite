<script setup lang="ts">
// agent 任务清单渲染：把 agent 经 TodoWrite 维护的结构化清单
// 渲染成带配套 SVG 状态图标的列表，随 agent 每次 TodoWrite 全量替换刷新
// （非一行原始 JSON）。对标 TUI live status 的勾选项任务清单。
import { computed } from 'vue'
import { useSessionStore } from '../stores/session'
import { t } from '../i18n'
import SessionAsideSection from './SessionAsideSection.vue'
import TodoStatusIcon from './icons/TodoStatusIcon.vue'

const props = withDefaults(
  defineProps<{ sessionId: string | null | undefined; open?: boolean }>(),
  { open: true },
)
const emit = defineEmits<{ (e: 'update:open', open: boolean): void }>()
const session = useSessionStore()
const todos = computed(() => session.todosOf(props.sessionId))

const doneCount = computed(() => todos.value.filter((td) => td.status === 'completed').length)
</script>

<template>
  <SessionAsideSection
    v-if="todos.length"
    class="todos"
    section="todos"
    :title="t('session.todos.title')"
    :open="open"
    @update:open="emit('update:open', $event)"
  >
    <template #meta>
      <span class="todos-prog mono">{{
        t('session.todos.progress', { done: doneCount, total: todos.length })
      }}</span>
    </template>
    <ul class="todos-list">
      <li
        v-for="(item, i) in todos"
        :key="i"
        class="todo"
        :class="{ done: item.status === 'completed', active: item.status === 'in_progress' }"
      >
        <TodoStatusIcon class="g" :class="item.status" :status="item.status" />
        <span class="txt">{{ item.content }}</span>
      </li>
    </ul>
  </SessionAsideSection>
</template>

<style scoped>
.todos-prog {
  font-size: 11px;
  color: var(--ink-faint);
}
.todos-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.todo {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--ink-2);
}
.todo .g {
  flex: none;
  width: 14px;
  height: 14px;
  margin-top: 2px;
  color: var(--ink-faint);
}
.todo .g.in_progress {
  color: var(--azure);
}
.todo .g.completed {
  color: var(--teal);
}
.todo.active .txt {
  color: var(--ink);
  font-weight: 600;
}
.todo.done .txt {
  color: var(--ink-faint);
  text-decoration: line-through;
}
</style>
