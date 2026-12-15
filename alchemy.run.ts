// darkroom's deployment: one isb stack (deploy/stack.yaml) in the org named by
// ISB_ORG. `mise run deploy` builds the image, then runs this with the image's
// digest and the settings in deploy.env.
import { readFileSync } from "node:fs";
import * as Isb from "@execution-associates/isb-alchemy";
import * as Alchemy from "alchemy";
import * as Effect from "effect/Effect";

const required = (name: string): string => {
  const value = process.env[name]?.trim();
  if (!value) throw new Error(`${name} is not set (deploy.env, or the deploy task for DARKROOM_IMAGE)`);
  return value;
};
const optional = (name: string): string => process.env[name]?.trim() ?? "";

export default Alchemy.Stack(
  "darkroom",
  { providers: Isb.providers(), state: Alchemy.localState() },
  Effect.gen(function* () {
    const stack = yield* Isb.Stack("darkroom", {
      name: "darkroom",
      compose: readFileSync(new URL("./deploy/stack.yaml", import.meta.url), "utf8"),
      vars: {
        // registry:darkroom:TAG@sha256:..., so a rebuilt image is a new
        // revision and an unchanged one restarts nothing.
        DARKROOM_IMAGE: required("DARKROOM_IMAGE"),
        ACCESS_TEAM: required("ACCESS_TEAM"),
        ACCESS_AUD: required("ACCESS_AUD"),
        PUBLIC_URL: optional("PUBLIC_URL"),
        ACCESS_PORT: optional("ACCESS_PORT") || "8121",
        AGY_MODEL: optional("AGY_MODEL"),
        AGY_EFFORT: optional("AGY_EFFORT"),
        ENGINE: optional("ENGINE") || "agy",
        CODEX_AUTH: required("CODEX_AUTH"),
        CODEX_MODEL: optional("CODEX_MODEL"),
        CODEX_EFFORT: optional("CODEX_EFFORT"),
      },
      // The images and both engines' conversations outlive a destroy.
      removeVolumes: false,
    });
    return { revisions: stack.revisions };
  }),
);
