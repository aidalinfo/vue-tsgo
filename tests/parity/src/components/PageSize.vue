<script setup lang="ts">
const model = defineModel<10 | 20 | 50>({ required: true })
</script>

<template>
  <select v-model.number="model">
    <option :value="10">10</option>
    <option :value="20">20</option>
    <option :value="50">50</option>
  </select>
</template>
