package local.portrelay;
import android.content.*;
import android.util.Log;
import java.io.File;

public final class Boot extends BroadcastReceiver {
 public void onReceive(Context context,Intent intent){
  if(!Intent.ACTION_BOOT_COMPLETED.equals(intent.getAction()))return;
  if(!new File(context.getFilesDir(),"client.json.autostart").isFile())return;
  try{context.startForegroundService(new Intent(context,Relay.class));}
  catch(IllegalStateException|SecurityException e){Log.w("PortRelay","系统限制了开机启动",e);}
 }
}
