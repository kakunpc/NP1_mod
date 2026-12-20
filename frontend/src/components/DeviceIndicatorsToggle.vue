<script setup lang="ts">
import {indicatorVisibility} from '../services/preferences'
</script>

<template>
  <label class="indicator-switch">
    <span>録画・LTE・Wi-Fi・APのアイコンを表示</span>
    <input v-model="indicatorVisibility" type="checkbox" role="switch" true-value="on" false-value="off">
  </label>
</template>

<style>
.layout-prefs>label.indicator-switch{flex-direction:row;align-items:center;justify-content:space-between;cursor:pointer;min-height:44px}
.indicator-switch input[type=checkbox]{appearance:none;flex:none;width:42px;height:24px;min-height:0;margin:0;padding:3px;border:0;border-radius:14px;background:var(--muted);cursor:pointer}
.indicator-switch input::before{content:"";display:block;width:18px;height:18px;border-radius:50%;background:white}
.indicator-switch input:checked{background:var(--accent)}
.indicator-switch input:checked::before{transform:translateX(18px)}
.indicator-switch input:focus-visible{outline:2px solid var(--accent);outline-offset:3px}
@media(forced-colors:active){.indicator-switch input[type=checkbox]{appearance:auto}.indicator-switch input::before{display:none}}
</style>
