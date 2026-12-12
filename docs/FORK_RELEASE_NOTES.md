## Fork 1.1.14

- Merge upstream through v2.15.1. Claude accounts now have separate usage histories, reset windows and alerts. Existing history follows the system default account.
- Search providers from the expanded sidebar. The compact view keeps the auto-start indicators, and the account selectors still support the fork's Antigravity bridges.
- Keep repeated readings compact per Claude account and use the retained readings to recognize flat usage when forecasting a reset.
- Verify downloaded updates against the fork release's SHA256SUMS before replacing the binary.
- Load dashboard assets locally and refresh cached scripts and styles when their content changes.
