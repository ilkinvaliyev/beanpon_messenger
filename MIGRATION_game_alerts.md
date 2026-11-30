# Game alerts — tables (Laravel migration)

"A table is looking for players" notifications (`gamealert` package, `docs/GAME_ALERTS.md`).
This repo has no AutoMigrate — the tables come from a Laravel migration. Until it runs, the
endpoints answer `503 ALERTS_UNAVAILABLE` and the apps hide the bell.

The migration is already in the Laravel repo:
`database/migrations/2026_11_30_000000_create_game_alert_tables.php` (the content below is the same
tables; nothing to create by hand — just run step 3).

## 1) Create the migration

```bash
php artisan make:migration create_game_alert_tables
```

## 2) Content

```php
<?php

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

return new class extends Migration
{
    public function up(): void
    {
        // Which games a user wants to hear about, and whose tables count.
        Schema::create('game_alert_subs', function (Blueprint $table) {
            $table->id();
            $table->foreignId('user_id')->constrained()->cascadeOnDelete();
            $table->string('game', 16);
            $table->string('scope', 8); // all | friends
            $table->timestamps();
            $table->unique(['user_id', 'game']);
            $table->index('game');
        });

        // Quiet hours on the user's own clock (minutes of the day, IANA zone).
        Schema::create('game_alert_prefs', function (Blueprint $table) {
            $table->unsignedBigInteger('user_id')->primary();
            $table->boolean('quiet_on')->default(false);
            $table->unsignedSmallInteger('quiet_from')->default(1380);
            $table->unsignedSmallInteger('quiet_to')->default(540);
            $table->string('tz', 64)->default('UTC');
            $table->timestamp('updated_at')->nullable();
            $table->foreign('user_id')->references('id')->on('users')->cascadeOnDelete();
        });

        // What was sent (the per-hour / per-day limits read it; trimmed after two days).
        Schema::create('game_alert_log', function (Blueprint $table) {
            $table->id();
            $table->unsignedBigInteger('user_id');
            $table->string('game', 16);
            $table->string('code', 16);
            $table->timestamp('created_at')->useCurrent();
            $table->index(['user_id', 'created_at']);
            $table->index('created_at');
        });
    }

    public function down(): void
    {
        Schema::dropIfExists('game_alert_log');
        Schema::dropIfExists('game_alert_prefs');
        Schema::dropIfExists('game_alert_subs');
    }
};
```

## 3) Run

```bash
php artisan migrate
```
