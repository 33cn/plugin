// Optional browser WASM invoice parser loader.
//
// This file is always served. If a built package is present next to it
// (rgb-invoice-parser.glue.js + rgb-invoice-parser.wasm, produced by `make copy` in
// rgb-sidecar/rgb-invoice-wasm), it loads the glue, initializes the wasm module and publishes
// `window.RGBInvoiceParser`. If either file is absent, it quietly does nothing and the demo
// keeps its existing local-sidecar fallback (config.localCompute.allowSidecarFallback).
(function () {
  'use strict';

  var GLUE = '/assets/rgb-invoice-parser.glue.js';
  var WASM = '/assets/rgb-invoice-parser.wasm';

  fetch(GLUE, { method: 'HEAD' })
    .then(function (res) {
      if (!res.ok) return; // no built package: leave the sidecar fallback in place
      var script = document.createElement('script');
      script.src = GLUE;
      script.onload = function () {
        if (typeof wasm_bindgen === 'undefined') return;
        wasm_bindgen({ module_or_path: WASM })
          .then(function () {
            window.RGBInvoiceParser = {
              parse: function (invoice) { return wasm_bindgen.parse(invoice); },
              build: function (fields) { return wasm_bindgen.build(fields); },
            };
            if (typeof window.updateParserStatus === 'function') window.updateParserStatus();
          })
          .catch(function (e) {
            console.warn('rgb-invoice-parser: wasm init failed:', e);
          });
      };
      script.onerror = function () {
        console.warn('rgb-invoice-parser: glue script failed to load');
      };
      document.head.appendChild(script);
    })
    .catch(function () {});
})();
