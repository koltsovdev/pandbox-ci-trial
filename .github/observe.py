"""Observe the signed upgrade in isolation. No proof or release is produced."""
from pathlib import Path
import sys

sys.path.insert(0, str(Path("candidate/.github/release").resolve()))
import release_acceptance
import release_host
from release_bundle import read_signed
from release_tag import ReleaseTag

TAG = ReleaseTag(**{
    "repository": "koltsovdev/pandbox",
    "repository_id": 1478543302,
    "run_attempt": 1,
    "run_id": 51182085103,
    "source": "bb603f748b6ab21817713223035743d443b19be1",
    "tag_object": "c71f05670fc68ed18f7b0b5d906ac4d5eb7d92fb",
    "tree": "758518dc2a51c13ee39f2cc9b4d1dbd181a285c4",
    "version": "v0.1.6",
    "workflow_sha256": "d77150cb82cd7f225857964ef6f993b53c9c374b650c07ffe77bc9fc1a71a20f"
})
RECEIPT = "ea18b682f5ec404cc178d95f28d98e86a1f5445e1e3a998ed70962b5167df28e"


def main():
    signed = read_signed(Path(sys.argv[1]), TAG, RECEIPT)
    print("Verified both archives and signed installer", flush=True)
    result = release_acceptance.restore(signed)
    if not (result["baseline_version"] == "v0.1.5" and result["result"] == "pass"
            and result["baseline_restored"] and result["prior_data_restored"] and result["later_data_excluded"]):
        raise ValueError()
    print("Upgrade and restore completed", flush=True)


if __name__ == "__main__":
    try:
        main()
    except release_host.AcceptanceError as error:
        if error.code in {"baseline_preparation", "baseline_preparation_timeout", "host_engine", "archived_baseline", "installer", "update_restore", "loopback_assets",
                           "installer_default_preparation", "harness_github_resolver_unavailable"}:
            print("Acceptance stage", error.code)
        raise SystemExit("Acceptance did not pass") from None
    except Exception:
        raise SystemExit("Trial did not complete") from None
