# i18n Maintenance Notes

ConnectRPC ErrorInfo currently carries no interpolation parameters. Detailed
error templates therefore use localized parameter-free fallbacks when parameters
are missing. Adding safe structured parameters is a separate backend change.

English core text remains available when locale requests fail. Business pages
need at least the selected-language or English resource; failures expose a retry
control. In an offline session, previously loaded page resources remain usable.

ESLint covers Vue template copy and accessible labels. Script-generated copy and
user/remote diagnostic fields still require review; the error formatter does not
show unknown transport diagnostics. User commands, logs, IDs, and protocol values
are intentionally preserved.

Cold-load timing depends on the network. No universal language-switch latency is
promised; bundle budgets and current-route request/caching behavior are tested.
