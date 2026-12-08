/**
 * BargainProxy Gateway — PI-Desktop provider contribution.
 *
 * This plugin declares one provider row in manifest.json and does nothing at
 * runtime. The Host materializes the row itself (ADR 0259) and discovers the
 * model list from the gateway's own GET /v1/models, so there is no background
 * service, no listening port and no credential handling here.
 */

async function onLoad() {}

async function onUnload() {}

module.exports = { onLoad, onUnload };
