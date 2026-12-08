import { createApp } from "vue";
import { createPinia } from "pinia";
import App from "./App.vue";
import { initSettings } from "./stores/settings";
import "./style.css";

document.addEventListener("contextmenu", (event) => event.preventDefault(), true);

initSettings();
createApp(App).use(createPinia()).mount("#app");
