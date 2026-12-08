// keep the dashboard as it is when a request fails: htmx 4 swaps every response by default,
// so without this an error text from a 4xx or 5xx would replace the page
if (typeof htmx !== "undefined") {
    htmx.config.noSwap = [204, 304, "4xx", "5xx"];
}

// initCharts finds all [data-echarts] and [data-map] containers and initialises ECharts
// instances from JSON data in their sibling <script type="application/json"> elements. map
// containers carry no data-echarts, so a page still running a charts.js without map support
// skips them and draws the other charts.
function initCharts() {
    if (typeof echarts === "undefined") return; // the CDN script failed to load
    document.querySelectorAll("[data-echarts], [data-map]").forEach(function (container) {
        var jsonScript = container.nextElementSibling;
        if (!jsonScript || jsonScript.type !== "application/json") return;

        var data;
        try {
            data = JSON.parse(jsonScript.textContent);
        } catch (e) {
            return;
        }

        // dispose existing instance before re-init
        var existing = echarts.getInstanceByDom(container);
        if (existing) {
            existing.dispose();
        }

        var theme = window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : null;
        var instance = echarts.init(container, theme);
        charts.push(instance);
        var mapName = container.dataset.map;
        if (!mapName) {
            instance.setOption(data);
            return;
        }
        // a map chart draws once its shapes are loaded; a failed load leaves it empty and is
        // tried again on the next swap
        loadMap(mapName, container.dataset.mapUrl).then(function () {
            if (!instance.isDisposed()) instance.setOption(data);
        }, function () {
            delete mapLoads[mapName];
        });
    });
}

// mapLoads holds the fetch of each map's GeoJSON by name, so a period switch reuses it
var mapLoads = {};

// loadMap fetches a GeoJSON file and registers it with ECharts under name, once
function loadMap(name, url) {
    if (!mapLoads[name]) {
        mapLoads[name] = fetch(url).then(function (resp) {
            if (!resp.ok) throw new Error("map " + url + ": " + resp.status);
            return resp.json();
        }).then(function (geo) {
            echarts.registerMap(name, geo);
        });
    }
    return mapLoads[name];
}

// charts holds every instance initCharts created, so the ones whose containers a swap
// removed from the page can be disposed instead of leaking across period switches
var charts = [];

// disposeDetached disposes the instances whose containers are no longer in the document
function disposeDetached() {
    charts = charts.filter(function (instance) {
        if (instance.isDisposed()) return false;
        if (instance.getDom().isConnected) return true;
        instance.dispose();
        return false;
    });
}

// resize all active chart instances when window size changes. a chart whose box has no width
// or no height is skipped, since ECharts 6.1.0 throws resizing a map to such a box; a later
// resize that finds it a size resizes it. each chart is resized on its own, so one that throws
// does not stop the charts after it.
window.addEventListener("resize", function () {
    charts.forEach(function (instance) {
        if (instance.isDisposed()) return;
        var box = instance.getDom();
        if (!box.clientWidth || !box.clientHeight) return;
        try {
            instance.resize();
        } catch (e) {
            console.error(e);
        }
    });
});

// after an htmx swap settles: drop the charts it removed, then draw the new ones
document.addEventListener("htmx:after:settle", function () {
    disposeDetached();
    initCharts();
});

// init charts on initial page load
document.addEventListener("DOMContentLoaded", function () {
    initCharts();
});
