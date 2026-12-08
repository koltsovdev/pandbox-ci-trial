import {expect, it} from "vitest";
import {publicReadiness} from "./useEnvironmentProfiles";
import type {EnvironmentProfile} from "../../api";

it("follows the server admission independently of expired metadata and a failed candidate", () => {
  const profile: EnvironmentProfile = {id:"p",name:"p",revision:1,status:"ready",
    definition:{tools:[{id:"codex",selector:{kind:"latest"}}],services:[]},
    ready:{workspace_image:"image",environment_fingerprint:"published",valid_until:"2000-01-01T00:00:00Z",tools:[],services:[]},
    admission:{state:"admitted",release_id:"release",metadata_fresh:false}};
  expect(publicReadiness(profile,Date.now()).status).toBe("ready");
  expect(publicReadiness({...profile,admission:{...profile.admission!,state:"rejected"}},Date.now()).status).toBe("failed");
  expect(publicReadiness({...profile,admission:{...profile.admission!,state:"waiting"}},Date.now()).status).toBe("preparing");
  // Responses without an admission decision keep the strict local fallback.
  expect(publicReadiness({...profile,admission:undefined},Date.now()).status).toBe("preparing");
});
