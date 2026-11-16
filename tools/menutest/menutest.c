/* menutest —— 用 libdbusmenu-gtk3 像桌面托盘宿主那样构建 GtkMenu，
 * 确定性地验证 clipstack 导出的 DBusMenu 是否能被客户端正确解析，
 * 并可选择激活某个菜单项（模拟真实点击），验证 Event("clicked") 是否送达。
 *
 * 编译：gcc -O2 -o menutest menutest.c $(pkg-config --cflags --libs gtk+-3.0) -ldl
 * 用法：menutest <bus-name> [menu-path] [activate-index]
 *       activate-index 从 1 开始（与打印的序号一致），0/缺省表示不激活。
 */
#include <gtk/gtk.h>
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>

typedef GtkWidget* (*menu_new_fn)(const gchar*, const gchar*);

/* pump 在 ms 毫秒内驱动 GTK/D-Bus 消息循环。 */
static void pump(int ms) {
    gint64 end = g_get_monotonic_time() + (gint64)ms * 1000;
    while (g_get_monotonic_time() < end) {
        while (gtk_events_pending()) gtk_main_iteration();
        g_usleep(5000);
    }
}

int main(int argc, char** argv) {
    gtk_init(&argc, &argv);
    if (argc < 2) { fprintf(stderr, "用法: menutest <bus-name> [menu-path] [activate-index]\n"); return 2; }

    void* h = dlopen("libdbusmenu-gtk3.so.4", RTLD_NOW);
    if (!h) { fprintf(stderr, "dlopen 失败: %s\n", dlerror()); return 1; }
    menu_new_fn fn = (menu_new_fn)dlsym(h, "dbusmenu_gtkmenu_new");
    if (!fn) { fprintf(stderr, "dlsym 失败\n"); return 1; }

    int activate = 0;
    if (argc > 3) activate = atoi(argv[3]);

    GtkWidget* menu = fn(argv[1], argc > 2 ? argv[2] : "/Menu");
    if (!menu) { fprintf(stderr, "创建菜单失败\n"); return 1; }
    gtk_widget_show_all(menu);

    /* 等异步 GetLayout 往返完成 */
    pump(1200);

    GList* kids = gtk_container_get_children(GTK_CONTAINER(menu));
    printf("菜单项数量: %d\n", g_list_length(kids));
    int i = 0;
    GtkMenuItem* target = NULL;
    for (GList* l = kids; l; l = l->next) {
        GtkMenuItem* mi = GTK_MENU_ITEM(l->data);
        const char* label = gtk_menu_item_get_label(mi);
        printf("  %d. [%s] %s (sensitive=%d)\n", ++i,
               GTK_IS_SEPARATOR_MENU_ITEM(mi) ? "分隔线" : "菜单项",
               label ? label : "",
               gtk_widget_get_sensitive(l->data));
        if (i == activate) target = mi;
    }

    if (activate > 0) {
        if (!target) { fprintf(stderr, "没有第 %d 项\n", activate); return 3; }
        printf("激活第 %d 项…\n", activate);
        gtk_menu_item_activate(target);
        pump(1200); /* 给 D-Bus 往返和对端处理留时间 */
        printf("激活完成\n");
    }
    return 0;
}
