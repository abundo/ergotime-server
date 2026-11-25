<template>
    <Toast position="top-right" />
    <ConfirmDialog />
    <RouterView />
</template>

<script setup>
import Toast from "primevue/toast";
import ConfirmDialog from "primevue/confirmdialog";
import { loadServerVersion } from "@/version";

loadServerVersion();
</script>
