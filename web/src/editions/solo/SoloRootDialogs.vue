<script setup lang="ts">
// 个人版自己的全站弹框（插槽 app.rootDialogs）：头像菜单里的「修改登录密码」。
import SoloPasswordDialog from './SoloPasswordDialog.vue'
import { passwordDialogOpen } from './passwordDialog'
</script>

<template>
  <SoloPasswordDialog v-if="passwordDialogOpen" @close="passwordDialogOpen = false" />
</template>
