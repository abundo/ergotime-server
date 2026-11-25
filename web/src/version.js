import { ref } from "vue";

// serverVersion is the string from GET /healthz, the same text as
// `ergotime-server --version`. Empty until that request succeeds.
export const serverVersion = ref("");

export async function loadServerVersion() {
  try {
    const res = await fetch("/healthz", { headers: { Accept: "application/json" } });
    if (!res.ok) {
      return;
    }
    const body = await res.json();
    if (typeof body.version === "string" && body.version.trim() !== "") {
      serverVersion.value = body.version.trim();
    }
  } catch {
    // Leave the version blank when the server cannot be reached.
  }
}
