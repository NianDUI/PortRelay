package local.portrelay;

import android.app.*;
import android.content.Intent;
import android.net.*;
import android.os.ParcelFileDescriptor;
import android.system.OsConstants;
import android.widget.Toast;
import java.io.*;
import java.net.*;
import org.json.*;

// Started only by an explicit action in Main, never by boot or pairing.
public final class LanVPN extends VpnService {
 static final String DISCONNECT="local.portrelay.DISCONNECT";
 private volatile LocalSocket control;
 private volatile boolean stopping;
 private boolean started;
 static boolean occupied(android.content.Context ctx) {
  ConnectivityManager mgr=ctx.getSystemService(ConnectivityManager.class);
  for(Network n:mgr.getAllNetworks()){
   NetworkCapabilities c=mgr.getNetworkCapabilities(n);
   if(c!=null && c.hasTransport(NetworkCapabilities.TRANSPORT_VPN))return true;
  }
  return false;
 }
 @Override public int onStartCommand(Intent intent,int flags,int startId){
  // Android holds a binding to an established VPN. stopService alone
  // cannot trigger onDestroy until we release the descriptor.
  if(intent!=null && DISCONNECT.equals(intent.getAction())){
   disconnect();
   stopSelf();
   return START_NOT_STICKY;
  }
  if(started)return START_NOT_STICKY;
  started=true;
  NotificationManager mgr=getSystemService(NotificationManager.class);
  mgr.createNotificationChannel(new NotificationChannel("lan","虚拟局域网",NotificationManager.IMPORTANCE_LOW));
  PendingIntent main=PendingIntent.getActivity(this,3,new Intent(this,Main.class),PendingIntent.FLAG_IMMUTABLE);
  startForeground(2,new Notification.Builder(this,"lan").setContentTitle("PortRelay 虚拟局域网")
   .setSmallIcon(R.drawable.relay_status).setContentText("仅连接已授权的对端地址").setContentIntent(main).build());
  new Thread(this::connect,"PortRelay-VPN").start();
  return START_NOT_STICKY;
 }
 private void connect(){
  try(LocalSocket socket=new LocalSocket()){
   control=socket;
   if(stopping)return;
   socket.connect(new LocalSocketAddress(new File(getFilesDir(),"vpn.sock").getPath(),LocalSocketAddress.Namespace.FILESYSTEM));
   if(socket.getPeerCredentials().getUid()!=android.os.Process.myUid())throw new IOException("核心身份校验失败");
   socket.setSoTimeout(12000);
   InputStream in=socket.getInputStream();
   String line=new BufferedReader(new InputStreamReader(in,"UTF-8")).readLine();
   if(line==null)throw new IOException("核心未提供有效的路由");
   JSONObject plan=new JSONObject(line);
   if(plan.has("error"))throw new IOException(plan.getString("error"));
   JSONArray peers=plan.getJSONArray("peers");
   if(peers.length()==0 || occupied(this))throw new IOException("当前没有可用对端或已有系统 VPN");
   String local=plan.getString("local");
   Builder b=new Builder().setSession("PortRelay").setMtu(1280).addAddress(local,32)
     .addDisallowedApplication(getPackageName()).allowFamily(OsConstants.AF_INET6);
   ConnectivityManager mgr=getSystemService(ConnectivityManager.class);
   for(int i=-1;i<peers.length();i++){
    String ip=i<0?local:peers.getString(i);
    InetAddress address=InetAddress.getByName(ip);
    if(!(address instanceof Inet4Address)||!address.isSiteLocalAddress())throw new IOException("虚拟 IP 无效");
    for(Network n:mgr.getAllNetworks()){
     LinkProperties link=mgr.getLinkProperties(n);
     if(link!=null)for(RouteInfo r:link.getRoutes()){
      if(!r.isDefaultRoute() && r.matches(address))throw new IOException("虚拟 IP 与现有网络冲突："+ip);
     }
    }
    if(i>=0)b.addRoute(ip,32);
   }
   if(stopping || prepare(this)!=null || occupied(this))return;
   try(ParcelFileDescriptor dev=b.establish()){
    if(dev==null)throw new IOException("系统未建立虚拟网卡");
    socket.setFileDescriptorsForSend(new FileDescriptor[]{dev.getFileDescriptor()});
    socket.getOutputStream().write(1);
    socket.setFileDescriptorsForSend(null);
    if(in.read()!=1)throw new IOException("授权已变化，请重新连接");
    socket.setSoTimeout(0);
    in.read();
   }
  }catch(Exception error){
   if(!stopping)new android.os.Handler(getMainLooper()).post(()->Toast.makeText(this,"虚拟局域网已断开 · "+error.getMessage(),Toast.LENGTH_LONG).show());
  }finally{control=null;stopSelf();}
 }
 private void disconnect(){
  stopping=true;
  LocalSocket s=control;
  if(s!=null)try{s.shutdownInput();}catch(IOException ignored){}
 }
 @Override public void onRevoke(){disconnect();super.onRevoke();}
 @Override public void onDestroy(){disconnect();super.onDestroy();}
}
