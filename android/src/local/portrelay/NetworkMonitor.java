package local.portrelay;

import android.net.*;
import android.os.Handler;
import android.os.HandlerThread;
import android.util.AtomicFile;
import android.util.Log;
import org.json.*;
import java.io.*;
import java.nio.charset.StandardCharsets;

// Only app-visible routes and network handles are handed to the local Go child.
final class NetworkMonitor implements Closeable {
    private final ConnectivityManager manager;
    private final AtomicFile file;
    private final HandlerThread thread = new HandlerThread("PortRelayNetworks");
    private final Handler handler;
    private boolean watching, watchingDefault;
    private String lastSnapshot;
    private volatile boolean closed;
    private final Runnable refresh = this::writeSnapshot;
    private final ConnectivityManager.NetworkCallback all = new Watch();
    private final ConnectivityManager.NetworkCallback active = new Watch();

    private final class Watch extends ConnectivityManager.NetworkCallback {
        private void schedule() {
            handler.removeCallbacks(refresh);
            handler.postDelayed(refresh, 450);
        }
        public void onAvailable(Network n) { schedule(); }
        public void onLost(Network n) { schedule(); }
        public void onBlockedStatusChanged(Network n, boolean blocked) { schedule(); }
        public void onLinkPropertiesChanged(Network n, LinkProperties p) { schedule(); }
        public void onCapabilitiesChanged(Network n, NetworkCapabilities c) { schedule(); }
    }

    NetworkMonitor(ConnectivityManager service, File path) {
        manager = service;
        file = new AtomicFile(path);
        thread.start();
        handler = new Handler(thread.getLooper());
        try {
            manager.registerNetworkCallback(new NetworkRequest.Builder().removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN).build(), all, handler);
            watching = true;
            manager.registerDefaultNetworkCallback(active, handler);
            watchingDefault = true;
        } catch (RuntimeException e) {
            Log.w("PortRelay","Network callbacks unavailable",e);
        }
        writeSnapshot();
    }

    // A network visible to ConnectivityManager can still be blocked for this UID.
    // Bind a new, unconnected socket only on network changes. No packets are sent.
    private static boolean bindable(Network network) {
        try (java.net.Socket socket = new java.net.Socket()) {
            network.bindSocket(socket);
            return true;
        } catch (IOException | SecurityException e) {
            return false;
        }
    }

    private synchronized void writeSnapshot() {
        if (closed) return;
        FileOutputStream out = null;
        try {
            JSONArray networks = new JSONArray();
            Network def = manager.getActiveNetwork();
            for (Network n : manager.getAllNetworks()) {
                NetworkCapabilities cap = manager.getNetworkCapabilities(n);
                LinkProperties links = manager.getLinkProperties(n);
                if (links == null || cap == null || links.getInterfaceName() == null) continue;
                boolean vpn = cap.hasTransport(NetworkCapabilities.TRANSPORT_VPN);
                if (vpn && !n.equals(def)) continue;
                if (!vpn && !cap.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_RESTRICTED)) continue;
                if (!vpn && !bindable(n)) continue;
                JSONArray routes = new JSONArray();
                for (RouteInfo r : links.getRoutes()) {
                    if (android.os.Build.VERSION.SDK_INT >= 33 && r.getType() != RouteInfo.RTN_UNICAST) continue;
                    routes.put(r.getDestination().toString());
                }
                networks.put(new JSONObject().put("Name",links.getInterfaceName())
                    .put("Default",n.equals(def)).put("VPN",vpn)
                    .put("Validated",cap.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED))
                    .put("Handle",n.getNetworkHandle()).put("Routes",routes));
            }
            String snapshot = networks.toString();
            if (snapshot.equals(lastSnapshot) && file.getBaseFile().exists()) return;
            out = file.startWrite();
            out.write(snapshot.getBytes(StandardCharsets.UTF_8));
            file.finishWrite(out);
            lastSnapshot = snapshot;
        } catch (Exception e) {
            if (out != null) file.failWrite(out);
            file.delete();
            Log.w("PortRelay","Network snapshot unavailable",e);
        }
    }

    public synchronized void close() {
        closed = true;
        if (watching) manager.unregisterNetworkCallback(all);
        if (watchingDefault) manager.unregisterNetworkCallback(active);
        handler.removeCallbacksAndMessages(null);
        thread.quitSafely();
        file.delete();
    }
}
